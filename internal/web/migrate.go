package web

import (
	"context"
	"net/http"

	"github.com/yomralioglumert/pgtool/internal/config"
	"github.com/yomralioglumert/pgtool/internal/engine"
	"github.com/yomralioglumert/pgtool/internal/migrate"
)

func migrateRoutes(mux *http.ServeMux) {
	type input struct {
		Conn    string `json:"conn"`
		Dir     string `json:"dir"`
		Name    string `json:"name"`
		From    string `json:"from"`
		Drop    bool   `json:"drop"`
		Version string `json:"version"`
		Applied bool   `json:"applied"`
		Steps   int    `json:"steps"`
	}
	handle := func(path string, fn func(ctx context.Context, conn, dir string, in input) (any, error)) {
		mux.HandleFunc("POST /api/migrate/"+path, func(w http.ResponseWriter, r *http.Request) {
			var in input
			if !readJSON(w, r, &in) {
				return
			}
			dir, err := migrate.Dir(in.Dir)
			if err != nil {
				fail(w, err)
				return
			}
			conn, err := config.ResolveConn(in.Conn)
			if err != nil {
				fail(w, err)
				return
			}
			v, err := fn(r.Context(), conn, dir, in)
			if err != nil {
				resp := map[string]any{"error": err.Error()}
				if v != nil {
					resp["result"] = v
				}
				writeJSON(w, http.StatusUnprocessableEntity, resp)
				return
			}
			writeJSON(w, http.StatusOK, v)
		})
	}

	handle("status", func(ctx context.Context, conn, dir string, _ input) (any, error) {
		es, err := migrate.Status(ctx, conn, dir)
		if err != nil {
			return nil, err
		}
		return map[string]any{"dir": dir, "migrations": es}, nil
	})
	handle("new", func(ctx context.Context, conn, dir string, in input) (any, error) {
		plan := &engine.MigrationPlan{}
		if in.From != "" {
			from, err := config.ResolveConn(in.From)
			if err != nil {
				return nil, err
			}
			if plan, err = engine.PlanMigration(ctx, engine.Options{From: from, To: conn, Drop: in.Drop}); err != nil {
				return nil, err
			}
			if len(plan.Changes) == 0 {
				return map[string]any{"path": "", "skipped": len(plan.Skipped)}, nil
			}
		}
		p, err := migrate.Create(dir, in.Name, plan.Up, plan.Down)
		return map[string]any{"path": p, "changes": len(plan.Changes), "skipped": len(plan.Skipped)}, err
	})
	// A closed browser tab must not stop a migration half way.
	handle("up", func(ctx context.Context, conn, dir string, in input) (any, error) {
		done, err := migrate.Up(context.WithoutCancel(ctx), conn, dir, migrate.Options{Steps: in.Steps})
		return map[string]any{"done": len(done)}, err
	})
	handle("down", func(ctx context.Context, conn, dir string, _ input) (any, error) {
		done, err := migrate.Down(context.WithoutCancel(ctx), conn, dir, migrate.Options{Steps: 1})
		return map[string]any{"done": len(done)}, err
	})
	handle("mark", func(ctx context.Context, conn, dir string, in input) (any, error) {
		return struct{}{}, migrate.Mark(ctx, conn, dir, in.Version, in.Applied)
	})
}
