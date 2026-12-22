package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/yomralioglumert/pgtool/internal/config"
	"github.com/yomralioglumert/pgtool/internal/engine"
	"github.com/yomralioglumert/pgtool/internal/mask"
)

// maskFlag does not split at commas: fixed:TEXT may contain one.
type maskFlag []string

func (m *maskFlag) String() string     { return strings.Join(*m, " ") }
func (m *maskFlag) Set(v string) error { *m = append(*m, v); return nil }

func loadMask(o *engine.Options, file string, rules []string) error {
	if file != "" {
		b, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		o.Mask = strings.Split(string(b), "\n")
		// An empty file must not turn into an unmasked copy.
		if r, err := mask.Parse(o.Mask); err != nil {
			return fmt.Errorf("%s: %w", file, err)
		} else if len(r) == 0 {
			return fmt.Errorf("%s has no mask rules", file)
		}
	}
	o.Mask = append(o.Mask, rules...)
	if len(o.Mask) == 0 {
		return nil
	}
	var err error
	o.MaskKey, err = config.MaskKey()
	return err
}

func cmdMask(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("mask", flag.ExitOnError)
	from := fs.String("from", os.Getenv("PGTOOL_FROM"), "source connection string or @name")
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), `Usage:
  pgtool mask --from @prod > mask.txt                    suggest rules by column name
  pgtool sync --from @prod --to @dev --mask-file mask.txt

A rule is [schema.]table.column=method, with * as wildcard. A later rule wins.
The line "auto" masks everything that this command would suggest.

Methods:
`+mask.Methods+`

The same value always gives the same result. The key for that is kept with the
saved connections; set PGTOOL_MASK_KEY to use the same key on several computers.
`)
	}
	fs.Parse(args)
	if *from == "" {
		return errors.New("--from is required")
	}
	conn, err := config.ResolveConn(*from)
	if err != nil {
		return err
	}
	rules, err := engine.SuggestMask(ctx, conn)
	if err != nil {
		return err
	}
	if len(rules) == 0 {
		fmt.Fprintln(os.Stderr, "No column looks like personal data by its name. Check the tables yourself too.")
		return nil
	}
	fmt.Println("# Guessed by column name. Check it: free text and JSON columns are not found.")
	for _, r := range rules {
		fmt.Println(r)
	}
	return nil
}
