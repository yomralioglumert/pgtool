package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/yomralioglumert/pgtool/internal/config"
	"github.com/yomralioglumert/pgtool/internal/health"
	"github.com/yomralioglumert/pgtool/internal/pg"
)

const healthUsage = `Usage:
  pgtool health --conn @prod [--json]      look once; exit code 1 when there are problems
  pgtool health add NAME --conn @prod --schedule "0 9 * * *" --notify CHANNEL[,CHANNEL]
  pgtool health list
  pgtool health run NAME...                check now, send a message when the problems changed
  pgtool health remove NAME

Schedules run inside pgtool serve. Without it, call "pgtool health run" from cron.
`

const notifyUsage = `Usage:
  pgtool notify add NAME --slack WEBHOOK_URL
  pgtool notify add NAME --smtp HOST:PORT --from ADDRESS --to ADDRESS[,ADDRESS] [--user U --password P]
  pgtool notify list
  pgtool notify test NAME
  pgtool notify remove NAME

Any secret can be a ${NAME} reference to an environment variable (quote it in the shell).
`

func cmdHealth(ctx context.Context, args []string) (int, error) {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return healthOnce(ctx, args)
	}
	cmd, args := args[0], args[1:]
	switch cmd {
	case "add":
		fs := flag.NewFlagSet("health add", flag.ExitOnError)
		var k config.Check
		var notify multi
		fs.StringVar(&k.Conn, "conn", "", "saved connection: @name or @name/database")
		fs.StringVar(&k.Schedule, "schedule", "", `cron schedule in local time, e.g. "0 9 * * *" or @daily`)
		fs.Var(&notify, "notify", "channel names")
		pos := parseMixed(fs, args)
		if len(pos) != 1 {
			return 0, errors.New("give one name\n\n" + healthUsage)
		}
		k.Notify = notify
		if err := config.Update(func(c *config.Config) error {
			if _, ok := c.Checks[pos[0]]; ok {
				return fmt.Errorf("health check %s already exists, remove it first", pos[0])
			}
			c.Checks[pos[0]] = k
			return nil
		}); err != nil {
			return 0, err
		}
		fmt.Println(green("Health check " + pos[0] + " saved."))
		return 0, nil
	case "list":
		c, err := config.Load()
		if err != nil {
			return 0, err
		}
		results, err := health.Results()
		if err != nil {
			return 0, err
		}
		for _, n := range names(c.Checks) {
			k := c.Checks[n]
			last := "not run yet"
			if r := results[n]; r != nil && r.Error != "" {
				last = red("failed ") + r.Time.Local().Format("2006-01-02 15:04") + ": " + oneLine(r.Error, 100)
			} else if r != nil {
				last = fmt.Sprintf("%d problems, %s", len(r.Report.Findings), r.Time.Local().Format("2006-01-02 15:04"))
			}
			sch := k.Schedule
			if sch == "" {
				sch = "manual"
			}
			fmt.Printf("%-20s %s  %s\n", n, dim(k.Conn+", "+sch+", tells "+strings.Join(k.Notify, ",")), last)
		}
		return 0, nil
	case "run":
		if len(args) == 0 {
			return 0, errors.New("name a health check")
		}
		failed := 0
		for _, n := range args {
			res, err := health.Run(ctx, n, false)
			if err != nil {
				failed++
				fmt.Fprintf(os.Stderr, "%s %s: %v\n", red("✗"), n, err)
				continue
			}
			fmt.Printf("%s %s: %d problems\n", green("✓"), n, len(res.Report.Findings))
		}
		if failed > 0 {
			return 0, fmt.Errorf("%d of %d health checks failed", failed, len(args))
		}
		return 0, nil
	case "remove":
		if len(args) != 1 {
			return 0, errors.New("give one name")
		}
		if err := config.Update(func(c *config.Config) error {
			if _, ok := c.Checks[args[0]]; !ok {
				return fmt.Errorf("unknown health check %q", args[0])
			}
			delete(c.Checks, args[0])
			return nil
		}); err != nil {
			return 0, err
		}
		return 0, health.Forget(args[0])
	}
	return 0, fmt.Errorf("unknown subcommand %q\n\n%s", cmd, healthUsage)
}

func healthOnce(ctx context.Context, args []string) (int, error) {
	fs := flag.NewFlagSet("health", flag.ExitOnError)
	conn := fs.String("conn", os.Getenv("PGTOOL_CONN"), "connection string or @name (or PGTOOL_CONN)")
	asJSON := fs.Bool("json", false, "print JSON")
	fs.Usage = func() { fmt.Fprint(fs.Output(), healthUsage) }
	fs.Parse(args)
	if *conn == "" {
		return 0, errors.New("--conn is required\n\n" + healthUsage)
	}
	url, err := config.ResolveConn(*conn)
	if err != nil {
		return 0, err
	}
	db, err := pg.Connect(ctx, url)
	if err != nil {
		return 0, err
	}
	defer db.Close()
	r, err := health.Check(ctx, db, health.DefaultLimits)
	if err != nil {
		return 0, err
	}
	code := 0
	if len(r.Findings) > 0 {
		code = 1
	}
	if *asJSON {
		return code, json.NewEncoder(os.Stdout).Encode(r)
	}
	for _, f := range r.Findings {
		mark := yellow("●")
		if f.Critical {
			mark = red("● CRITICAL")
		}
		fmt.Printf("%s %s  %s\n  %s\n", mark, bold(f.Kind), f.Object, f.Detail)
		if f.Fix != "" {
			fmt.Println("  " + dim(f.Fix))
		}
	}
	if code == 0 {
		fmt.Println(green("No problems found."))
	}
	for _, n := range r.Notes {
		fmt.Println(dim("note: " + n))
	}
	return code, nil
}

func cmdNotify(ctx context.Context, args []string) error {
	cmd, args, err := sub(args, notifyUsage)
	if err != nil {
		return err
	}
	switch cmd {
	case "add":
		fs := flag.NewFlagSet("notify add", flag.ExitOnError)
		ch := config.Channel{Type: "email"}
		hook := fs.String("slack", "", "Slack incoming webhook URL")
		fs.StringVar(&ch.SMTP, "smtp", "", "mail server as host:port")
		fs.StringVar(&ch.User, "user", "", "SMTP user")
		fs.StringVar(&ch.Secret, "password", "", "SMTP password")
		fs.StringVar(&ch.From, "from", "", "sender address")
		fs.StringVar(&ch.To, "to", "", "recipients, comma separated")
		pos := parseMixed(fs, args)
		if len(pos) != 1 {
			return errors.New("give one channel name\n\n" + notifyUsage)
		}
		if *hook != "" {
			ch = config.Channel{Type: "slack", Secret: *hook}
		}
		if err := config.Update(func(c *config.Config) error {
			if _, ok := c.Channels[pos[0]]; ok {
				return fmt.Errorf("channel %s already exists, remove it first", pos[0])
			}
			c.Channels[pos[0]] = ch
			return nil
		}); err != nil {
			return err
		}
		fmt.Println(green("Channel "+pos[0]+" saved.") + " Try it with: pgtool notify test " + pos[0])
		notePlain()
		return nil
	case "list":
		c, err := config.Load()
		if err != nil {
			return err
		}
		for _, n := range names(c.Channels) {
			ch := c.Channels[n]
			where := ""
			if ch.Type == "email" {
				where = ch.To + dim(" through "+ch.SMTP)
			}
			fmt.Printf("%-20s %-6s %s\n", n, ch.Type, where)
		}
		return nil
	case "test", "remove":
		if len(args) != 1 {
			return errors.New("give one channel name")
		}
		if cmd == "remove" {
			return config.Update(func(c *config.Config) error {
				if _, ok := c.Channels[args[0]]; !ok {
					return fmt.Errorf("unknown channel %q", args[0])
				}
				delete(c.Channels, args[0])
				return nil
			})
		}
		c, err := config.Load()
		if err != nil {
			return err
		}
		ch, ok := c.Channels[args[0]]
		if !ok {
			return fmt.Errorf("unknown channel %q", args[0])
		}
		if err := health.SendTest(ctx, ch); err != nil {
			return err
		}
		fmt.Println(green("✓ ") + "test message sent")
		return nil
	}
	return fmt.Errorf("unknown subcommand %q\n\n%s", cmd, notifyUsage)
}
