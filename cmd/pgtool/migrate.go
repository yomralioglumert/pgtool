package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/yomralioglumert/pgtool/internal/config"
	"github.com/yomralioglumert/pgtool/internal/engine"
	"github.com/yomralioglumert/pgtool/internal/migrate"
)

const migrateUsage = `Usage:
  pgtool migrate new NAME                       create an empty migration
  pgtool migrate new NAME --from @dev --to @prod   fill it with the schema difference
  pgtool migrate status --to @prod
  pgtool migrate up     --to @prod [--steps N] [--dry-run]
  pgtool migrate down   --to @prod [--steps N]  undo the newest (default 1)
  pgtool migrate mark VERSION --to @dev         record as applied without running it (--undo: the opposite)

The files are in ./migrations, or the folder given with --dir or PGTOOL_MIGRATIONS.
`

func cmdMigrate(ctx context.Context, args []string) error {
	cmd, args, err := sub(args, migrateUsage)
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("migrate "+cmd, flag.ExitOnError)
	dir := fs.String("dir", cmp.Or(os.Getenv("PGTOOL_MIGRATIONS"), "migrations"), "folder with the migration files")
	to := fs.String("to", os.Getenv("PGTOOL_TO"), "database to migrate: connection string or @name")
	var o migrate.Options
	var from *string
	var drop, dry, yes, undo, asJSON *bool
	var include, exclude multi
	switch cmd {
	case "new":
		// No default from PGTOOL_FROM: "new NAME" alone means an empty file.
		from = fs.String("from", "", "database that already has the wanted schema")
		drop = fs.Bool("drop", false, "also drop what does not exist in --from")
		fs.Var(&include, "include", "only these tables (globs)")
		fs.Var(&exclude, "exclude", "skip these tables (globs)")
	case "status":
		asJSON = fs.Bool("json", false, "print JSON")
	case "up", "down":
		fs.IntVar(&o.Steps, "steps", 0, "most migrations to run")
		fs.DurationVar(&o.LockTimeout, "lock-timeout", 0, "give up when a table stays locked this long, e.g. 5s")
		yes = fs.Bool("yes", false, "do not ask for confirmation")
		dry = fs.Bool("dry-run", false, "print the SQL, change nothing")
	case "mark":
		undo = fs.Bool("undo", false, "record as not applied")
	default:
		return fmt.Errorf("unknown subcommand %q\n\n%s", cmd, migrateUsage)
	}
	pos := parseMixed(fs, args)
	if want := map[string]int{"new": 1, "mark": 1}[cmd]; len(pos) != want {
		return errors.New("wrong number of arguments\n\n" + migrateUsage)
	}
	folder, err := migrate.Dir(*dir)
	if err != nil {
		return err
	}
	if cmd != "new" || *from != "" {
		if *to == "" {
			return errors.New("--to is required")
		}
		if *to, err = config.ResolveConn(*to); err != nil {
			return err
		}
	}
	o.Log = func(s string) { fmt.Println(green("✓ ") + s) }

	switch cmd {
	case "new":
		var plan engine.MigrationPlan
		if *from != "" {
			src, err := config.ResolveConn(*from)
			if err != nil {
				return err
			}
			p, err := engine.PlanMigration(ctx, engine.Options{From: src, To: *to, Drop: *drop, Include: include, Exclude: exclude})
			if err != nil {
				return err
			}
			if len(p.Skipped) > 0 {
				fmt.Fprintln(os.Stderr, yellow(fmt.Sprintf("%d objects exist only in --to and are left alone, use --drop to remove them", len(p.Skipped))))
			}
			if len(p.Changes) == 0 {
				fmt.Println("The schemas are the same, no file was created.")
				return nil
			}
			plan = *p
		}
		path, err := migrate.Create(folder, pos[0], plan.Up, plan.Down)
		if err != nil {
			return err
		}
		fmt.Println(green("✓ ") + path)
		if *from != "" {
			fmt.Printf("%d changes. Read the file before you apply it.\n", len(plan.Changes))
		}
		return nil
	case "status":
		es, err := migrate.Status(ctx, *to, folder)
		if err != nil {
			return err
		}
		if *asJSON {
			return json.NewEncoder(os.Stdout).Encode(es)
		}
		for _, e := range es {
			printMigration(e)
		}
		if len(es) == 0 {
			fmt.Println("No migrations in " + folder)
		}
		return nil
	case "mark":
		if err := migrate.Mark(ctx, *to, folder, pos[0], !*undo); err != nil {
			return err
		}
		fmt.Println(green("✓ ") + pos[0] + " marked")
		return nil
	}

	// up and down
	es, err := migrate.Status(ctx, *to, folder)
	if err != nil {
		return err
	}
	var plan []migrate.Entry
	if cmd == "up" {
		for _, e := range es {
			if e.State == migrate.Pending && (o.Steps <= 0 || len(plan) < o.Steps) {
				plan = append(plan, e)
			}
		}
		o.Steps = len(plan) // apply what was shown, not files that appear meanwhile
	} else {
		for i := len(es) - 1; i >= 0 && len(plan) < max(1, o.Steps); i-- {
			if es[i].State != migrate.Pending {
				plan = append(plan, es[i])
			}
		}
	}
	if len(plan) == 0 {
		fmt.Println("Nothing to do.")
		return nil
	}
	for _, e := range plan {
		if *dry {
			sql := e.SQL
			if cmd == "down" {
				sql = e.DownSQL
			}
			fmt.Printf("-- %s %s\n%s\n\n", e.Version, e.Name, sql)
		} else {
			printMigration(e)
		}
	}
	if *dry {
		return nil
	}
	if q := map[string]string{"up": "Apply", "down": "Undo"}[cmd]; !*yes && !confirm(fmt.Sprintf("\n%s %d migration(s)?", q, len(plan))) {
		fmt.Println("Aborted, nothing changed.")
		return nil
	}
	if cmd == "up" {
		_, err = migrate.Up(ctx, *to, folder, o)
	} else {
		_, err = migrate.Down(ctx, *to, folder, o)
	}
	return err
}

func printMigration(e migrate.Entry) {
	state, note := string(e.State), ""
	switch e.State {
	case migrate.Applied:
		state = green(state)
	case migrate.Pending:
		state = yellow(state)
		if e.Late {
			note = "older than an applied one"
		}
	case migrate.Changed:
		state, note = red(state), "the file was edited after it was applied"
	case migrate.Missing:
		state, note = red(state), "applied, but the file is gone"
	}
	if e.AppliedAt != nil {
		note = e.AppliedAt.Local().Format("2006-01-02 15:04") + "  " + note
	}
	fmt.Printf("%s  %-40s %s  %s\n", e.Version, e.Name, state, dim(note))
}
