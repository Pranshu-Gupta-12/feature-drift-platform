package main

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// querier is a connection, a pool or a transaction.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

type totals struct {
	Oldest     map[string]time.Duration // per kind of job: how long the oldest that nobody has started has waited
	Workspaces map[string]string        // id to name
}

// readTotals calls the two functions of migration 0043, the only things
// fddp_health may do.
func readTotals(ctx context.Context, q querier) (totals, error) {
	out := totals{Oldest: map[string]time.Duration{}, Workspaces: map[string]string{}}
	rows, err := q.Query(ctx, `SELECT kind, oldest_seconds FROM health_waiting_jobs()`)
	if err != nil {
		return totals{}, err
	}
	var kind, id, name string
	var oldest float64
	if _, err := pgx.ForEachRow(rows, []any{&kind, &oldest}, func() error {
		out.Oldest[kind] = time.Duration(oldest * float64(time.Second))
		return nil
	}); err != nil {
		return totals{}, err
	}
	if rows, err = q.Query(ctx, `SELECT id::text, name FROM health_workspaces()`); err != nil {
		return totals{}, err
	}
	if _, err := pgx.ForEachRow(rows, []any{&id, &name}, func() error {
		out.Workspaces[id] = name
		return nil
	}); err != nil {
		return totals{}, err
	}
	return out, nil
}
