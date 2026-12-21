package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// errBaselineUnavailable means the model version has no baseline with
// computed statistics visible to its tenant. Permanent for the window: it
// is SKIPPED (R4). Every other error from the store is transient.
var errBaselineUnavailable = errors.New("no baseline with computed statistics")

var errInvalidTenant = errors.New("tenant id is not a well-formed UUID")

// baseline is the statistics selected for one window.
type baseline struct {
	ID    string
	Stats []byte // baselines.computed_stats as JSON text, passed verbatim to the bridge
}

// baselineStore reads baselines from the OLTP database as fddp_stream
// through stream_latest_baseline (0031, Task 30: the login has no table
// privilege; the function selects among the given tenant's rows only).
// There is no cache: every window flush reads the current selection.
type baselineStore struct {
	pool    *pgxpool.Pool
	timeout time.Duration
}

// latestQuery is the contract's baseline selection (in 0031's
// stream_latest_baseline): the newest baseline of the tenant's model version
// that has computed statistics, ties broken by id.
const latestQuery = `
SELECT id::text, computed_stats::text
  FROM stream_latest_baseline($1::uuid, $2::uuid)`

// Latest returns the selected baseline, errBaselineUnavailable, or a
// transient error.
func (s *baselineStore) Latest(ctx context.Context, tenantID, modelVersionID string) (*baseline, error) {
	if !isUUID(tenantID) || !isUUID(modelVersionID) {
		return nil, errInvalidTenant
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("baseline store: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var b baseline
	var stats string
	err = tx.QueryRow(ctx, latestQuery, tenantID, modelVersionID).Scan(&b.ID, &stats)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errBaselineUnavailable
	}
	if err != nil {
		return nil, fmt.Errorf("baseline store: select: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("baseline store: commit: %w", err)
	}
	b.Stats = []byte(stats)
	return &b, nil
}
