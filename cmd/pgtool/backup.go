package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/yomralioglumert/pgtool/internal/backup"
	"github.com/yomralioglumert/pgtool/internal/config"
)

const storageUsage = `Usage:
  pgtool storage add NAME --path DIR
  pgtool storage add NAME --bucket B --access-key K --secret-key S [--endpoint URL] [--region R] [--prefix P]
  pgtool storage list
  pgtool storage remove NAME

Any value can be a ${NAME} reference to an environment variable (quote it in the shell).
`

const backupUsage = `Usage:
  pgtool backup add NAME --url URL --storage NAME [--schedule "0 3 * * *"] [--passphrase P] [--keep-last N] [--keep-days N]
  pgtool backup remove NAME        forget the job, keep its files
  pgtool backup run NAME... | --all
  pgtool backup list [NAME]
  pgtool backup verify NAME [FILE] read a backup completely without restoring it
`

// parseMixed parses flags that may come before or after positional arguments.
func parseMixed(fs *flag.FlagSet, args []string) []string {
	var pos []string
	for {
		fs.Parse(args)
		if fs.NArg() == 0 {
			return pos
		}
		pos, args = append(pos, fs.Arg(0)), fs.Args()[1:]
	}
}

func sub(args []string, usage string) (string, []string, error) {
	if len(args) == 0 {
		return "", nil, errors.New("missing subcommand\n\n" + usage)
	}
	return args[0], args[1:], nil
}

func cmdStorage(ctx context.Context, args []string) error {
	cmd, args, err := sub(args, storageUsage)
	if err != nil {
		return err
	}
	switch cmd {
	case "add":
		fs := flag.NewFlagSet("storage add", flag.ExitOnError)
		var s config.Storage
		fs.StringVar(&s.Path, "path", "", "local folder, absolute")
		fs.StringVar(&s.Bucket, "bucket", "", "S3 bucket")
		fs.StringVar(&s.Endpoint, "endpoint", "", "S3 endpoint, e.g. https://<account>.r2.cloudflarestorage.com (empty: AWS)")
		fs.StringVar(&s.Region, "region", "", "S3 region (default us-east-1 on AWS, auto elsewhere)")
		fs.StringVar(&s.Prefix, "prefix", "", "folder inside the bucket")
		fs.StringVar(&s.AccessKey, "access-key", "", "S3 access key id")
		fs.StringVar(&s.SecretKey, "secret-key", "", "S3 secret access key")
		pos := parseMixed(fs, args)
		if len(pos) != 1 {
			return errors.New("give one storage name\n\n" + storageUsage)
		}
		s.Type = "local"
		if s.Bucket != "" {
			s.Type = "s3"
		}
		if err := config.Update(func(c *config.Config) error {
			if _, ok := c.Storages[pos[0]]; ok {
				return fmt.Errorf("storage %s already exists, remove it first", pos[0])
			}
			c.Storages[pos[0]] = s
			if err := c.Validate(); err != nil {
				return err
			}
			return backup.CheckStorage(ctx, s)
		}); err != nil {
			return err
		}
		fmt.Println(green("Storage " + pos[0] + " saved."))
		notePlain()
		return nil
	case "list":
		c, err := config.Load()
		if err != nil {
			return err
		}
		for _, n := range names(c.Storages) {
			s := c.Storages[n]
			where := s.Path
			if s.Type == "s3" {
				where = strings.TrimSuffix(s.Bucket+"/"+s.Prefix, "/") + " " + dim(s.Endpoint)
			}
			fmt.Printf("%-20s %-6s %s\n", n, s.Type, where)
		}
		return nil
	case "remove":
		if len(args) != 1 {
			return errors.New("give one storage name")
		}
		return config.Update(func(c *config.Config) error {
			if _, ok := c.Storages[args[0]]; !ok {
				return fmt.Errorf("unknown storage %q", args[0])
			}
			delete(c.Storages, args[0])
			return nil
		})
	}
	return fmt.Errorf("unknown subcommand %q\n\n%s", cmd, storageUsage)
}

func cmdBackup(ctx context.Context, args []string) error {
	cmd, args, err := sub(args, backupUsage)
	if err != nil {
		return err
	}
	switch cmd {
	case "add":
		fs := flag.NewFlagSet("backup add", flag.ExitOnError)
		var b config.Backup
		fs.StringVar(&b.URL, "url", "", "connection string, @name or @name/database")
		fs.StringVar(&b.Storage, "storage", "", "storage name")
		fs.StringVar(&b.Schedule, "schedule", "", `cron schedule in local time, e.g. "0 3 * * *" or @daily (runs inside pgtool serve)`)
		fs.StringVar(&b.Passphrase, "passphrase", "", "encrypt backups with this passphrase; without it they cannot be restored")
		fs.IntVar(&b.KeepLast, "keep-last", 0, "keep the newest N backups")
		fs.IntVar(&b.KeepDays, "keep-days", 0, "keep backups younger than N days")
		pos := parseMixed(fs, args)
		if len(pos) != 1 {
			return errors.New("give one job name\n\n" + backupUsage)
		}
		if err := config.Update(func(c *config.Config) error {
			if _, ok := c.Backups[pos[0]]; ok {
				return fmt.Errorf("backup %s already exists, remove it first", pos[0])
			}
			c.Backups[pos[0]] = b
			_, err := c.Conn(b.URL)
			return err
		}); err != nil {
			return err
		}
		fmt.Println(green("Backup job " + pos[0] + " saved."))
		notePlain()
		return nil
	case "remove":
		if len(args) != 1 {
			return errors.New("give one job name")
		}
		return config.Update(func(c *config.Config) error {
			if _, ok := c.Backups[args[0]]; !ok {
				return fmt.Errorf("unknown backup job %q", args[0])
			}
			delete(c.Backups, args[0])
			return nil
		})
	}

	c, err := config.Load()
	if err != nil {
		return err
	}
	switch cmd {
	case "run":
		fs := flag.NewFlagSet("backup run", flag.ExitOnError)
		all := fs.Bool("all", false, "run every job")
		jobs := parseMixed(fs, args)
		if *all {
			jobs = names(c.Backups)
		}
		if len(jobs) == 0 {
			return errors.New("name a job or use --all")
		}
		failed := 0
		for _, n := range jobs {
			j, err := backup.OpenJob(c, n)
			if err == nil {
				var res *backup.Result
				if res, err = j.Run(ctx, nil); err == nil {
					fmt.Println(green("✓ ") + res.Summary())
					continue
				}
				err = errors.New(j.CleanError(err))
			}
			// One broken job must not stop the others.
			failed++
			fmt.Fprintf(os.Stderr, "%s %s: %v\n", red("✗"), n, err)
			if ctx.Err() != nil {
				break
			}
		}
		if failed > 0 {
			return fmt.Errorf("%d of %d backups failed", failed, len(jobs))
		}
		return nil
	case "list":
		jobs := args
		if len(jobs) == 0 {
			jobs = names(c.Backups)
		}
		for _, n := range jobs {
			j, err := backup.OpenJob(c, n)
			if err != nil {
				return err
			}
			files, err := j.List(ctx)
			if err != nil {
				return fmt.Errorf("%s: %w", n, err)
			}
			b := c.Backups[n]
			sch := b.Schedule
			if sch == "" {
				sch = "manual"
			}
			fmt.Printf("%s  %s\n", bold(n), dim(c.Display(b.URL)+" → "+b.Storage+", "+sch))
			for _, f := range files {
				fmt.Printf("  %s  %10s  %s\n", f.Time.Local().Format("2006-01-02 15:04:05"), backup.Size(f.Size), f.Name)
			}
			if len(files) == 0 {
				fmt.Println(dim("  no backups yet"))
			}
		}
		return nil
	case "verify":
		if len(args) < 1 || len(args) > 2 {
			return errors.New("usage: pgtool backup verify NAME [FILE]")
		}
		j, f, err := findFile(ctx, c, args)
		if err != nil {
			return err
		}
		if err := j.Verify(ctx, f, "", nil); err != nil {
			return err
		}
		fmt.Println(green("✓ ") + f.Name + " is readable")
		return nil
	}
	return fmt.Errorf("unknown subcommand %q\n\n%s", cmd, backupUsage)
}

func cmdRestore(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("restore", flag.ExitOnError)
	var o backup.RestoreOptions
	fs.StringVar(&o.NewDB, "new-db", "", "create this database and restore into it")
	fs.BoolVar(&o.Overwrite, "overwrite", false, "replace the objects in the existing database")
	fs.StringVar(&o.To, "to", "", "restore to this connection string or @name instead of the job's own")
	fs.BoolVar(&o.NoOwner, "no-owner", false, "skip ownership and grants")
	fs.IntVar(&o.Jobs, "jobs", 1, "parallel jobs; with more than 1 a failed restore is not rolled back")
	fs.StringVar(&o.Passphrase, "passphrase", "", "passphrase, when it is not the job's current one")
	yes := fs.Bool("yes", false, "do not ask for confirmation")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "Usage: pgtool restore JOB [FILE] (--new-db NAME | --overwrite) [flags]\n\nFILE is a name from \"pgtool backup list\"; the default is the newest backup.")
		fs.PrintDefaults()
	}
	pos := parseMixed(fs, args)
	if len(pos) < 1 || len(pos) > 2 {
		return errors.New("usage: pgtool restore JOB [FILE] (--new-db NAME | --overwrite)")
	}
	c, err := config.Load()
	if err != nil {
		return err
	}
	j, f, err := findFile(ctx, c, pos)
	if err != nil {
		return err
	}
	target, err := j.Target(o)
	if err != nil {
		return err
	}
	if o.Overwrite && !*yes && !confirm(fmt.Sprintf("Overwrite %s with %s?", target, f.Name)) {
		fmt.Println("Aborted, nothing changed.")
		return nil
	}
	err = j.Restore(ctx, f, o, func(p string) { fmt.Fprintln(os.Stderr, dim("· "+p)) }, nil)
	if err != nil {
		return errors.New(j.CleanError(err))
	}
	fmt.Println(green("✓ ") + f.Name + " restored into " + target)
	return nil
}

func findFile(ctx context.Context, c *config.Config, args []string) (*backup.Job, backup.File, error) {
	j, err := backup.OpenJob(c, args[0])
	if err != nil {
		return nil, backup.File{}, err
	}
	f, err := j.Find(ctx, slices.Concat(args[1:], []string{""})[0])
	return j, f, err
}

func names[T any](m map[string]T) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
