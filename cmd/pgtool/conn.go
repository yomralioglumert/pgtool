package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"

	"github.com/yomralioglumert/pgtool/internal/config"
	"github.com/yomralioglumert/pgtool/internal/pg"
	"golang.org/x/term"
)

const connUsage = `Usage:
  pgtool conn add NAME URL [flags]   save a connection; asks for the password when URL has none
  pgtool conn list
  pgtool conn test NAME|URL          try address, port, SSL, sign in and permissions one by one
  pgtool conn remove NAME

Flags of add:
  --ssh USER@HOST[:PORT]   reach the database through this SSH server
  --ssh-key FILE           private key for it; default: the SSH agent and the keys in ~/.ssh
  --connect-timeout SEC    how long to wait for the server (default 10)
  --query-timeout SEC      stop typed queries after this time (default: no limit)
  --password-stdin         read the database password from standard input

Use a saved connection anywhere a connection string is accepted, as @NAME or @NAME/DATABASE.
`

func cmdConn(ctx context.Context, args []string) error {
	cmd, args, err := sub(args, connUsage)
	if err != nil {
		return err
	}
	switch cmd {
	case "add":
		fs := flag.NewFlagSet("conn add", flag.ExitOnError)
		stdin := fs.Bool("password-stdin", false, "read the password from standard input")
		via := fs.String("ssh", "", "reach the database through this SSH server, as user@host or user@host:port")
		key := fs.String("ssh-key", "", "private key file for the SSH server")
		wait := fs.Int("connect-timeout", 0, "seconds to wait for the server")
		limit := fs.Int("query-timeout", 0, "seconds after which a typed query is stopped")
		pos := parseMixed(fs, args)
		if len(pos) != 2 {
			return errors.New("give a name and a connection string\n\n" + connUsage)
		}
		ci, err := pg.ParseConninfo(pos[1])
		if err != nil {
			return err
		}
		if err := addSSH(ci, *via, *key); err != nil {
			return err
		}
		for k, v := range map[string]int{"connect_timeout": *wait, "query_timeout": *limit} {
			if v != 0 {
				ci[k] = strconv.Itoa(v)
			}
		}
		pw := ci["password"]
		delete(ci, "password")
		switch {
		case *stdin:
			line, err := bufio.NewReader(os.Stdin).ReadString('\n')
			if err != nil && line == "" {
				return fmt.Errorf("read password: %w", err)
			}
			pw = strings.TrimRight(line, "\r\n")
		case pw == "" && term.IsTerminal(int(os.Stdin.Fd())):
			if pw, err = ask("Password (empty for none): "); err != nil {
				return err
			}
		}
		if ci["ssh_host"] != "" && ci["ssh_password"] == "" && !*stdin && term.IsTerminal(int(os.Stdin.Fd())) {
			if ci["ssh_password"], err = ask("SSH password, or passphrase of the SSH key (empty for none): "); err != nil {
				return err
			}
		}
		if err := config.Update(func(c *config.Config) error {
			if _, ok := c.Connections[pos[0]]; ok {
				return fmt.Errorf("connection %s already exists, remove it first", pos[0])
			}
			c.Connections[pos[0]] = config.Connection{Params: ci, Password: pw}
			return nil
		}); err != nil {
			return err
		}
		fmt.Println(green("Connection " + pos[0] + " saved."))
		notePlain()
		return nil
	case "list":
		c, err := config.Load()
		if err != nil {
			return err
		}
		for _, n := range names(c.Connections) {
			fmt.Printf("@%-20s %s\n", n, c.Display("@"+n))
		}
		return nil
	case "test":
		if len(args) != 1 {
			return errors.New("give one connection name or connection string")
		}
		return testConn(ctx, args[0])
	case "remove":
		if len(args) != 1 {
			return errors.New("give one connection name")
		}
		return config.Update(func(c *config.Config) error {
			if _, ok := c.Connections[args[0]]; !ok {
				return fmt.Errorf("unknown connection %q", args[0])
			}
			delete(c.Connections, args[0])
			return nil
		})
	}
	return fmt.Errorf("unknown subcommand %q\n\n%s", cmd, connUsage)
}

func ask(prompt string) (string, error) {
	fmt.Fprint(os.Stderr, prompt)
	b, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Fprintln(os.Stderr)
	return string(b), err
}

// addSSH puts the values of --ssh and --ssh-key into ci.
func addSSH(ci pg.Conninfo, via, key string) error {
	if key != "" {
		ci["ssh_key"] = key
	}
	if via == "" {
		return nil
	}
	i := strings.LastIndexByte(via, '@')
	if i <= 0 {
		return errors.New("write --ssh as user@host or user@host:port")
	}
	ci["ssh_user"], ci["ssh_host"] = via[:i], strings.Trim(via[i+1:], "[]")
	if h, p, err := net.SplitHostPort(via[i+1:]); err == nil {
		ci["ssh_host"], ci["ssh_port"] = h, p
	}
	return nil
}

func testConn(ctx context.Context, name string) error {
	// A plain word is the name of a saved connection.
	saved := !strings.ContainsAny(name, "=:")
	if saved {
		name = "@" + strings.TrimPrefix(name, "@")
	}
	for {
		conn, err := config.ResolveConn(name)
		if err != nil {
			return err
		}
		d := pg.Diagnose(ctx, conn)
		for _, s := range d.Steps {
			mark := green("✓")
			switch s.State {
			case "warn":
				mark = yellow("!")
			case "bad":
				mark = red("✗")
			}
			fmt.Printf("%s %-12s %s %s\n", mark, s.Name, s.Detail, dim(fmt.Sprintf("(%d ms)", s.Millis)))
			if s.Hint != "" {
				fmt.Printf("  %-12s %s\n", "", s.Hint)
			}
		}
		if d.OK {
			return nil
		}
		profile, _, _ := strings.Cut(strings.TrimPrefix(name, "@"), "/")
		if d.SSHHostKey == "" || !saved || !term.IsTerminal(int(os.Stdin.Fd())) || !confirm("\nIs "+d.SSHHostKey+" the key of your SSH server?") {
			return errors.New("the connection does not work")
		}
		if err := config.Update(func(c *config.Config) error {
			p, ok := c.Connections[profile]
			if !ok {
				return fmt.Errorf("unknown connection %q", profile)
			}
			p.Params["ssh_host_key"] = d.SSHHostKey
			return nil
		}); err != nil {
			return err
		}
	}
}

// notePlain warns when secrets had to stay in the config file.
func notePlain() {
	c, err := config.Load()
	if err != nil || c.PlainSecrets() == 0 {
		return
	}
	p, _ := config.Path()
	fmt.Fprintln(os.Stderr, yellow("No system keychain is in use: passwords are stored as plain text in "+p+" (readable only by you)."))
}
