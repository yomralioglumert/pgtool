// Command pgtool is a light PostgreSQL toolbox: schema and data diff/sync
// between two databases, backup and restore, with a CLI and an embedded web UI.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/yomralioglumert/pgtool/internal/config"
	"github.com/yomralioglumert/pgtool/internal/datasync"
	"github.com/yomralioglumert/pgtool/internal/engine"
	"github.com/yomralioglumert/pgtool/internal/schemadiff"
	"github.com/yomralioglumert/pgtool/internal/web"
)

var version = "dev"

const usage = `pgtool - fast PostgreSQL diff, sync & backup

Usage:
  pgtool diff  --from URL --to URL [flags]   show schema and data differences
  pgtool sync  --from URL --to URL [flags]   make the databases match
  pgtool mask  --from URL                    suggest rules to anonymize personal data in diff/sync
  pgtool query --conn @NAME "SQL"            run SQL, read only unless --write
  pgtool monitor --conn @NAME [--watch 2s]   activity, locks, slow queries, sizes and bloat
  pgtool health --conn @NAME                 unused or duplicate indexes, foreign keys without index, vacuum
  pgtool health add|list|remove|run          check on a schedule and send a message when something changes
  pgtool notify add|list|test|remove         Slack and e-mail channels for those messages
  pgtool migrate new|status|up|down|mark     versioned schema changes as SQL files
  pgtool conn    add|list|test|remove        saved connections, passwords in the system keychain
  pgtool storage add|list|remove             where backups are kept (local disk, S3, R2)
  pgtool backup  add|remove|run|list|verify  back up databases
  pgtool restore JOB [FILE] [flags]          restore a backup
  pgtool serve [--addr 127.0.0.1:8080]       start the web UI and the backup scheduler
  pgtool user    add|list|role|password|remove   accounts for the web UI
  pgtool version

Every connection string can be a saved connection: @name or @name/database.
--from and --to can also come from PGTOOL_FROM and PGTOOL_TO.
Run "pgtool <command> -h" for the flags of a command.

Exit codes for diff: 0 no differences, 1 differences found, 2 error.
Exit codes for health --conn: 0 no problems, 1 problems found, 2 error.
`

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, strings.Split(v, ",")...); return nil }

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var err error
	code := 0
	switch os.Args[1] {
	case "diff":
		code, err = cmdDiffSync(ctx, os.Args[2:], false)
	case "sync":
		code, err = cmdDiffSync(ctx, os.Args[2:], true)
	case "query":
		err = cmdQuery(ctx, os.Args[2:])
	case "monitor":
		err = cmdMonitor(ctx, os.Args[2:])
	case "health":
		code, err = cmdHealth(ctx, os.Args[2:])
	case "notify":
		err = cmdNotify(ctx, os.Args[2:])
	case "migrate":
		err = cmdMigrate(ctx, os.Args[2:])
	case "mask":
		err = cmdMask(ctx, os.Args[2:])
	case "conn":
		err = cmdConn(ctx, os.Args[2:])
	case "storage":
		err = cmdStorage(ctx, os.Args[2:])
	case "backup":
		err = cmdBackup(ctx, os.Args[2:])
	case "restore":
		err = cmdRestore(ctx, os.Args[2:])
	case "serve":
		err = cmdServe(ctx, os.Args[2:])
	case "user":
		err = cmdUser(os.Args[2:])
	case "version", "--version", "-v":
		fmt.Println("pgtool", version)
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", os.Args[1], usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(2)
	}
	os.Exit(code)
}

func cmdDiffSync(ctx context.Context, args []string, isSync bool) (int, error) {
	name := "diff"
	if isSync {
		name = "sync"
	}
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	var o engine.Options
	var include, exclude multi
	var mode string
	fs.StringVar(&o.From, "from", os.Getenv("PGTOOL_FROM"), "source connection string or @name (side A)")
	fs.StringVar(&o.To, "to", os.Getenv("PGTOOL_TO"), "target connection string or @name (side B)")
	fs.StringVar(&mode, "mode", "one-way", "one-way (from -> to) or two-way")
	fs.StringVar(&o.Conflict, "conflict", "from", "two-way: who wins when both sides changed: from | to | skip | newer:<column>")
	schemaOnly := fs.Bool("schema-only", false, "only schema")
	dataOnly := fs.Bool("data-only", false, "only data")
	fs.Var(&include, "include", "only these tables (globs, comma separated or repeated): public.*, orders")
	fs.Var(&exclude, "exclude", "skip these tables (globs)")
	fs.IntVar(&o.BatchSize, "batch", 2000, "rows per batch")
	asJSON := fs.Bool("json", false, "print the report as JSON")
	sqlOnly := fs.Bool("sql", false, "print only the schema SQL script")
	var masks maskFlag
	fs.Var(&masks, "mask", "one-way: replace personal data, e.g. users.email=email (repeat; see pgtool mask -h)")
	maskFile := fs.String("mask-file", "", "file with one mask rule per line")
	quiet := fs.Bool("q", false, "no progress output")
	var yes, dry *bool
	if isSync {
		fs.BoolVar(&o.Drop, "drop", false, "one-way: also drop objects that do not exist in source")
		fs.BoolVar(&o.Delete, "delete", false, "one-way: also delete rows that do not exist in source")
		fs.BoolVar(&o.FireTriggers, "fire-triggers", false, "let user triggers run while writing rows (default: replica mode, triggers off)")
		yes = fs.Bool("yes", false, "do not ask for confirmation")
		dry = fs.Bool("dry-run", false, "show the plan, change nothing")
	}
	fs.Parse(args)
	o.Mode = datasync.Mode(mode)
	o.Schema, o.Data = !*dataOnly, !*schemaOnly
	o.Include, o.Exclude = include, exclude
	if err := loadMask(&o, *maskFile, masks); err != nil {
		return 2, err
	}
	for _, s := range []*string{&o.From, &o.To} {
		v, err := config.ResolveConn(*s)
		if err != nil {
			return 2, err
		}
		*s = v
	}

	log := func(s string) {
		if !*quiet && !*asJSON && !*sqlOnly {
			fmt.Fprintln(os.Stderr, dim("· "+s))
		}
	}
	rep, err := engine.Run(ctx, o, log)
	if err != nil {
		return 2, err
	}
	if !isSync || *dry {
		output(rep, *asJSON, *sqlOnly)
		if hasDiff(rep) {
			return 1, nil
		}
		return 0, nil
	}
	if !hasDiff(rep) {
		fmt.Println(green("Already in sync."))
		return 0, nil
	}
	output(rep, false, false)
	if !*yes {
		if !confirm("\nApply these changes?") {
			fmt.Println("Aborted, nothing changed.")
			return 0, nil
		}
	}
	o.Apply = true
	rep, err = engine.Run(ctx, o, log)
	if rep != nil {
		fmt.Println()
		output(rep, *asJSON, false)
	}
	if err != nil {
		return 2, err
	}
	fmt.Println(green("\nDone."))
	return 0, nil
}

func confirm(q string) bool {
	fmt.Print(bold(q + " [y/N] "))
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	a := strings.ToLower(strings.TrimSpace(line))
	return a == "y" || a == "yes"
}

func cmdServe(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := fs.String("addr", "127.0.0.1:8080", "listen address; other computers can reach it with e.g. 0.0.0.0:8080")
	login := fs.Bool("login", false, "ask people to sign in with user accounts (always on when other computers can reach the address and PGTOOL_PASSWORD is not set)")
	fs.Parse(args)
	log := func(s string) { fmt.Fprintln(os.Stderr, time.Now().Format("2006-01-02 15:04:05"), s) }
	return web.Serve(ctx, *addr, os.Getenv("PGTOOL_PASSWORD"), *login, log)
}

func hasDiff(r *engine.Report) bool {
	if len(r.ToTarget)+len(r.ToSource) > 0 {
		return true
	}
	for _, t := range r.Data {
		if t.Differs() {
			return true
		}
	}
	return false
}

func output(r *engine.Report, asJSON, sqlOnly bool) {
	if asJSON {
		e := json.NewEncoder(os.Stdout)
		e.SetIndent("", "  ")
		e.Encode(r)
		return
	}
	if sqlOnly {
		writeSQL(os.Stdout, "target ("+r.To+")", r.ToTarget)
		if len(r.ToSource) > 0 {
			writeSQL(os.Stdout, "source ("+r.From+")", r.ToSource)
		}
		return
	}
	verb := "Plan"
	if r.Applied {
		verb = "Applied"
	}
	fmt.Printf("%s  %s %s %s  (%s)\n", bold(verb), r.From, map[datasync.Mode]string{datasync.OneWay: "→", datasync.TwoWay: "⇄"}[r.Mode], r.To, r.Mode)
	printChanges("Schema → target", r.ToTarget)
	if r.Mode == datasync.TwoWay {
		printChanges("Schema → source", r.ToSource)
	}
	if len(r.Skipped) > 0 {
		fmt.Printf("\n%s\n", yellow(fmt.Sprintf("Not applied (%d): use --drop in one-way mode, or --conflict from|to in two-way mode", len(r.Skipped))))
		for _, c := range r.Skipped {
			fmt.Printf("  %s %-10s %s %s\n", dim(c.Symbol()), c.Object, c.Name, dim(c.Detail))
		}
	}
	if r.Data != nil {
		fmt.Printf("\n%s\n", bold("Data"))
		same := 0
		for _, t := range r.Data {
			switch {
			case t.Skipped != "":
				fmt.Printf("  %-40s %s\n", t.Table, yellow("skipped: "+t.Skipped))
			case !t.Differs():
				same++
			default:
				fmt.Printf("  %-40s %s %s %s\n", t.Table, green(fmt.Sprintf("only-from %d", t.OnlyFrom)),
					red(fmt.Sprintf("only-to %d", t.OnlyTo)), yellow(fmt.Sprintf("changed %d", t.Changed)))
				if r.Applied {
					fmt.Printf("  %-40s %s\n", "", dim(fmt.Sprintf("target +%d ~%d -%d   source +%d ~%d   conflicts skipped %d",
						t.InsertedTo, t.UpdatedTo, t.DeletedTo, t.InsertedFrom, t.UpdatedFrom, t.Conflicts)))
				}
			}
		}
		if same > 0 {
			fmt.Printf("  %s\n", dim(fmt.Sprintf("%d tables identical", same)))
		}
		if len(r.Masked) > 0 {
			fmt.Printf("  %s %s\n", green(fmt.Sprintf("%d columns masked:", len(r.Masked))), dim(strings.Join(r.Masked, ", ")))
		}
		if n := len(r.Unmasked); n > 0 {
			more := ""
			if n > 5 {
				more = fmt.Sprintf(" and %d more", n-5)
			}
			fmt.Printf("  %s\n", yellow("copied unmasked, looks like personal data: "+strings.Join(r.Unmasked[:min(n, 5)], ", ")+more))
		}
		if r.DataNote != "" {
			fmt.Printf("  %s\n", dim("note: "+r.DataNote))
		}
	}
	fmt.Printf("\n%s\n", dim("took "+r.Duration))
}

func printChanges(title string, cs []schemadiff.Change) {
	fmt.Printf("\n%s (%d)\n", bold(title), len(cs))
	if len(cs) == 0 {
		fmt.Println(dim("  no changes"))
	}
	for _, c := range cs {
		sym := c.Symbol()
		switch c.Category {
		case schemadiff.Add:
			sym = green(sym)
		case schemadiff.Remove:
			sym = red(sym)
		default:
			sym = yellow(sym)
		}
		fmt.Printf("  %s %-10s %s %s\n", sym, c.Object, c.Name, dim(c.Detail))
	}
}

func writeSQL(w io.Writer, title string, cs []schemadiff.Change) {
	fmt.Fprintf(w, "-- pgtool schema changes for %s\nBEGIN;\n", title)
	for _, c := range cs {
		fmt.Fprintf(w, "\n-- %s %s %s\n", c.Category, c.Object, c.Name)
		for _, s := range c.SQL {
			fmt.Fprintln(w, s)
		}
	}
	fmt.Fprintln(w, "\nCOMMIT;")
}

var color = func() bool {
	fi, err := os.Stdout.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0 && os.Getenv("NO_COLOR") == ""
}()

func paint(code, s string) string {
	if !color {
		return s
	}
	return "\033[" + code + "m" + s + "\033[0m"
}
func bold(s string) string   { return paint("1", s) }
func dim(s string) string    { return paint("2", s) }
func red(s string) string    { return paint("31", s) }
func green(s string) string  { return paint("32", s) }
func yellow(s string) string { return paint("33", s) }
