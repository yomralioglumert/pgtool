package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/yomralioglumert/pgtool/internal/auth"
	"github.com/yomralioglumert/pgtool/internal/config"
	"golang.org/x/term"
)

const userUsage = `Usage:
  pgtool user add NAME [--role admin|editor|viewer] [--password-stdin]
  pgtool user list
  pgtool user role NAME ROLE
  pgtool user password NAME [--password-stdin]   set a new password, for example when an admin is locked out
  pgtool user remove NAME

Accounts for the web UI, used by "pgtool serve --login" and on servers. Changes work at once.

  viewer  sees diffs, backups, migrations and monitoring; changes nothing and runs no SQL
  editor  also runs SQL, syncs, migrations, backups and restores on saved connections
  admin   also manages connections, storages and users
`

func cmdUser(args []string) error {
	cmd, args, err := sub(args, userUsage)
	if err != nil {
		return err
	}
	p, err := config.Path()
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("user "+cmd, flag.ExitOnError)
	fs.Usage = func() { fmt.Fprint(os.Stderr, userUsage) }
	role := fs.String("role", "", "admin, editor or viewer")
	stdin := fs.Bool("password-stdin", false, "read the password from standard input")
	pos := parseMixed(fs, args)
	want := map[string]int{"add": 1, "list": 0, "role": 2, "password": 1, "remove": 1}
	n, ok := want[cmd]
	if !ok {
		return fmt.Errorf("unknown subcommand %q\n\n%s", cmd, userUsage)
	}
	if len(pos) != n {
		return errors.New("wrong number of arguments\n\n" + userUsage)
	}
	st, err := auth.Open(filepath.Dir(p))
	if err != nil {
		return err
	}
	switch cmd {
	case "list":
		us, err := st.Users()
		if err != nil {
			return err
		}
		for _, u := range us {
			fmt.Printf("%-30s %s\n", u.Name, u.Role)
		}
		return nil
	case "role":
		err = st.SetRole(pos[0], auth.Role(pos[1]))
	case "remove":
		err = st.Remove(pos[0])
	case "add":
		if *role == "" {
			return errors.New("choose a --role: admin, editor or viewer")
		}
		fallthrough
	case "password":
		var pw string
		if pw, err = readPassword(*stdin); err != nil {
			return err
		}
		if cmd == "add" {
			err = st.Add(pos[0], pw, auth.Role(*role))
		} else {
			err = st.SetPassword(pos[0], pw, "")
		}
	}
	if err != nil {
		return err
	}
	fmt.Println(green("Done."))
	return nil
}

func readPassword(stdin bool) (string, error) {
	if stdin || !term.IsTerminal(int(os.Stdin.Fd())) {
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && line == "" {
			return "", fmt.Errorf("read password: %w", err)
		}
		return strings.TrimRight(line, "\r\n"), nil
	}
	ask := func(q string) (string, error) {
		fmt.Fprint(os.Stderr, q)
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		return string(b), err
	}
	a, err := ask("New password: ")
	if err != nil {
		return "", err
	}
	b, err := ask("Again: ")
	if err == nil && a != b {
		err = errors.New("the passwords are not the same")
	}
	return a, err
}
