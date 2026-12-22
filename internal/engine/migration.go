package engine

import (
	"context"
	"fmt"
	"strings"

	"github.com/yomralioglumert/pgtool/internal/pg"
	"github.com/yomralioglumert/pgtool/internal/schemadiff"
)

// MigrationPlan is the SQL that brings To to the schema of From, and back.
type MigrationPlan struct {
	Up      string
	Down    string
	Changes []schemadiff.Change // in Up
	Skipped []schemadiff.Change // only in To, kept because Drop is off
}

// PlanMigration compares two schemas. Only the schema options are used.
func PlanMigration(ctx context.Context, opt Options) (*MigrationPlan, error) {
	opt.Mode, opt.Schema, opt.Data, opt.Apply = "", true, false, false
	if err := opt.normalize(); err != nil {
		return nil, err
	}
	from, err := pg.Connect(ctx, opt.From)
	if err != nil {
		return nil, fmt.Errorf("source: %w", err)
	}
	defer from.Close()
	to, err := pg.Connect(ctx, opt.To)
	if err != nil {
		return nil, fmt.Errorf("target: %w", err)
	}
	defer to.Close()
	fromCat, toCat, err := loadBoth(ctx, from, to)
	if err != nil {
		return nil, err
	}
	p := &MigrationPlan{Changes: opt.filterChanges(schemadiff.Diff(fromCat, toCat))}
	back := opt.filterChanges(schemadiff.Diff(toCat, fromCat))
	if !opt.Drop {
		// What stays in place on the way up must not be created on the way back.
		p.Skipped = schemadiff.Filter(p.Changes, schemadiff.Remove)
		p.Changes = schemadiff.Filter(p.Changes, schemadiff.Add, schemadiff.Modify)
		back = schemadiff.Filter(back, schemadiff.Modify, schemadiff.Remove)
	}
	p.Up, p.Down = script(p.Changes), script(back)
	for _, c := range p.Changes {
		if c.Object == "type" && c.Detail == "new enum values" {
			p.Down += fmt.Sprintf("\n-- NOTE: PostgreSQL cannot remove the new values of enum %s.\n", c.Name)
		}
	}
	return p, nil
}

func script(cs []schemadiff.Change) string {
	if len(cs) == 0 {
		return ""
	}
	var b strings.Builder
	// Functions may use objects that are created later in the file.
	b.WriteString("SET LOCAL check_function_bodies = off;\n")
	for _, c := range cs {
		fmt.Fprintf(&b, "\n-- %s %s %s\n", c.Category, c.Object, strings.ReplaceAll(c.Name, "\n", " "))
		if len(c.SQL) == 0 || strings.Contains(c.Detail, "manual change") {
			fmt.Fprintf(&b, "-- TODO: %s\n", strings.ReplaceAll(c.Detail, "\n", " "))
		}
		for _, s := range c.SQL {
			b.WriteString(s + "\n")
		}
	}
	return b.String()
}
