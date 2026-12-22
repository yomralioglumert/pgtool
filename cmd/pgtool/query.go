package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/yomralioglumert/pgtool/internal/config"
	"github.com/yomralioglumert/pgtool/internal/query"
)

func cmdQuery(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("query", flag.ExitOnError)
	conn := fs.String("conn", os.Getenv("PGTOOL_CONN"), "connection string or @name (or PGTOOL_CONN)")
	format := fs.String("format", "table", "table, csv or json")
	write := fs.Bool("write", false, "allow changes; without it the session is read only")
	limit := fs.Int("limit", 1000, "table format: most rows to show, 0 for all")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "Usage: pgtool query --conn @NAME [flags] \"SQL\"\n\nUse - as SQL to read it from standard input. csv and json write all rows of the first result.")
		fs.PrintDefaults()
	}
	pos := parseMixed(fs, args)
	if len(pos) != 1 || *conn == "" {
		return errors.New("usage: pgtool query --conn @NAME [flags] \"SQL\"")
	}
	sql := pos[0]
	if sql == "-" {
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			return err
		}
		sql = string(b)
	}
	url, err := config.ResolveConn(*conn)
	if err != nil {
		return err
	}
	if *format != "table" {
		w, err := query.NewWriter(os.Stdout, *format)
		if err != nil {
			return err
		}
		return query.Export(ctx, url, sql, 0, *write, w)
	}
	rep, err := query.Run(ctx, url, sql, query.Options{Write: *write, MaxRows: *limit})
	for _, n := range rep.Notices {
		fmt.Fprintln(os.Stderr, dim(n))
	}
	for _, r := range rep.Results {
		printTable(r)
	}
	return err
}

func printTable(r *query.Result) {
	if len(r.Columns) == 0 {
		fmt.Println(r.Tag)
		return
	}
	const maxWidth = 60
	clean := strings.NewReplacer("\n", "↵", "\r", "", "\t", " ")
	cell := func(v *string) string {
		if v == nil {
			return "NULL"
		}
		s := clean.Replace(*v)
		if utf8.RuneCountInString(s) > maxWidth {
			s = string([]rune(s)[:maxWidth-1]) + "…"
		}
		return s
	}
	rows := make([][]string, len(r.Rows))
	width := make([]int, len(r.Columns))
	for i, c := range r.Columns {
		width[i] = utf8.RuneCountInString(c.Name)
	}
	for i, row := range r.Rows {
		rows[i] = make([]string, len(row))
		for k, v := range row {
			rows[i][k] = cell(v)
			width[k] = max(width[k], utf8.RuneCountInString(rows[i][k]))
		}
	}
	line := func(get func(int) string) string {
		var b strings.Builder
		for i := range width {
			s := get(i)
			b.WriteString(s + strings.Repeat(" ", width[i]-utf8.RuneCountInString(s)+2))
		}
		return strings.TrimRight(b.String(), " ")
	}
	fmt.Println(bold(line(func(i int) string { return r.Columns[i].Name })))
	for _, row := range rows {
		fmt.Println(line(func(i int) string { return row[i] }))
	}
	note := fmt.Sprintf("(%d rows)", len(rows))
	if r.Truncated {
		note = fmt.Sprintf("(first %d rows, use --limit or --format csv for more)", len(rows))
	}
	fmt.Println(dim(note))
}
