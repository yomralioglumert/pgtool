package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/yomralioglumert/pgtool/internal/config"
	"github.com/yomralioglumert/pgtool/internal/pg"
	"golang.org/x/term"
)

const connUsage = `Usage:
  pgtool conn add NAME URL [--password-stdin]   save a connection; asks for the password when URL has none
  pgtool conn list
  pgtool conn test NAME
  pgtool conn remove NAME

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
		pos := parseMixed(fs, args)
		if len(pos) != 2 {
			return errors.New("give a name and a connection string\n\n" + connUsage)
		}
		ci, err := pg.ParseConninfo(pos[1])
		if err != nil {
			return err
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
			fmt.Fprint(os.Stderr, "Password (empty for none): ")
			b, err := term.ReadPassword(int(os.Stdin.Fd()))
			fmt.Fprintln(os.Stderr)
			if err != nil {
				return err
			}
			pw = string(b)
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
			return errors.New("give one connection name")
		}
		conn, err := config.ResolveConn("@" + strings.TrimPrefix(args[0], "@"))
		if err != nil {
			return err
		}
		v, err := pg.Probe(ctx, conn)
		if err != nil {
			return err
		}
		fmt.Println(green("✓ ") + "PostgreSQL " + v)
		return nil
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

// notePlain warns when secrets had to stay in the config file.
func notePlain() {
	c, err := config.Load()
	if err != nil || c.PlainSecrets() == 0 {
		return
	}
	p, _ := config.Path()
	fmt.Fprintln(os.Stderr, yellow("No system keychain is in use: passwords are stored as plain text in "+p+" (readable only by you)."))
}
