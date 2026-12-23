package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

const (
	dbTimeout              = 15 * time.Second
	sanitisedErrorMaxBytes = 256
)

// newPool opens and pings a pool. The DSN contains the password, so it is
// never included in errors or logs; only the role and host are.
func newPool(ctx context.Context, d dbConfig) (*pgxpool.Pool, error) {
	pcfg, err := pgxpool.ParseConfig(d.dsn())
	if err != nil {
		return nil, fmt.Errorf("postgres config for role %s: invalid", d.User)
	}
	pool, err := pgxpool.NewWithConfig(ctx, pcfg)
	if err != nil {
		return nil, fmt.Errorf("postgres pool for role %s: %s", d.User, errorClass(err))
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("postgres unreachable as role %s at %s:%s/%s: %s", d.User, d.Host, d.Port, d.Database, errorClass(err))
	}
	return pool, nil
}

// errorClass returns a short, single-line description of err for the log.
func errorClass(err error) string {
	if err == nil {
		return ""
	}
	s := strings.ToValidUTF8(strings.Join(strings.Fields(err.Error()), " "), "?")
	if len(s) > sanitisedErrorMaxBytes {
		cut := sanitisedErrorMaxBytes
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut] + "…"
	}
	return s
}

// tenantCount is how many predictions of one tenant and month a batch holds.
type tenantCount struct {
	TenantID    string `json:"tenant_id"`
	Period      string `json:"period"`
	Predictions int64  `json:"predictions"`
}

// meterFuncs is all fddp_usage_meter can do: migration 0037's definer
// functions (it has no table privilege).
type meterFuncs interface {
	// Offset is the next offset of the partition that has not been counted.
	Offset(ctx context.Context, partition int32) (int64, error)
	// Record adds the counts of offsets [from, next) and moves the stored
	// offset, in one transaction. recorded is false, and nothing changed,
	// when from is no longer the stored offset. unknown is how many events
	// belonged to a tenant that does not exist (not counted).
	Record(ctx context.Context, partition int32, from, next int64, counts []tenantCount) (unknown int64, recorded bool, err error)
	Tenants(ctx context.Context) ([]string, error)
	RecordStorage(ctx context.Context, tenantID string, bytes int64) error
}

type pgxMeterFuncs struct{ pool *pgxpool.Pool }

func (f *pgxMeterFuncs) Offset(ctx context.Context, partition int32) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()
	var n int64
	err := f.pool.QueryRow(ctx, `SELECT usage_meter_offset($1, $2)`, PredictionsRawTopic, partition).Scan(&n)
	return n, err
}

func (f *pgxMeterFuncs) Record(ctx context.Context, partition int32, from, next int64, counts []tenantCount) (int64, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()
	if counts == nil {
		counts = []tenantCount{} // a JSON array, never null
	}
	body, err := json.Marshal(counts)
	if err != nil {
		return 0, false, err
	}
	var unknown *int64
	if err := f.pool.QueryRow(ctx, `SELECT usage_meter_record($1, $2, $3, $4, $5::jsonb)`,
		PredictionsRawTopic, partition, from, next, string(body)).Scan(&unknown); err != nil {
		return 0, false, err
	}
	if unknown == nil {
		return 0, false, nil
	}
	return *unknown, true, nil
}

func (f *pgxMeterFuncs) Tenants(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()
	rows, err := f.pool.Query(ctx, `SELECT t::text FROM usage_storage_tenants() AS t`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func (f *pgxMeterFuncs) RecordStorage(ctx context.Context, tenantID string, bytes int64) error {
	ctx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()
	_, err := f.pool.Exec(ctx, `SELECT usage_storage_record($1::uuid, $2)`, tenantID, bytes)
	return err
}

// pgxUsageRepo reads usage as fddp_usage in the tenant transaction: the
// database binds the gateway's verified tenant (authmiddleware.BeginTx),
// then app.tenant_id is set for row-level security.
type pgxUsageRepo struct{ pool *pgxpool.Pool }

// Usage returns the month's predictions and the latest storage measurement
// (which an earlier month may hold until this month's first one).
func (r *pgxUsageRepo) Usage(ctx context.Context, tenantID, period string) (*UsageSummary, error) {
	if !tenantIDPattern.MatchString(tenantID) {
		return nil, errors.New("tenant id is not a well-formed UUID")
	}
	ctx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()
	tx, err := authmiddleware.BeginTx(ctx, r.pool, tenantID, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL app.tenant_id = '%s'", tenantID)); err != nil {
		return nil, fmt.Errorf("set app.tenant_id: %w", err)
	}
	u := &UsageSummary{TenantID: tenantID, Period: period}
	err = tx.QueryRow(ctx, `
		SELECT coalesce((SELECT predictions_ingested FROM usage_counters WHERE tenant_id = $1::uuid AND period = $2), 0),
		       coalesce(s.storage_bytes, 0), s.storage_measured_at
		  FROM (SELECT 1) AS one
		  LEFT JOIN LATERAL (SELECT storage_bytes, storage_measured_at FROM usage_counters
		                      WHERE tenant_id = $1::uuid AND storage_measured_at IS NOT NULL
		                      ORDER BY storage_measured_at DESC LIMIT 1) AS s ON true`,
		tenantID, period).Scan(&u.PredictionsIngested, &u.StorageBytes, &u.StorageMeasuredAt)
	if err != nil {
		return nil, fmt.Errorf("read usage: %w", err)
	}
	if u.StorageMeasuredAt != nil {
		t := u.StorageMeasuredAt.UTC()
		u.StorageMeasuredAt = &t
	}
	return u, tx.Commit(ctx)
}
