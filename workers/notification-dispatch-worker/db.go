package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	delivery "github.com/feature-drift-platform/packages/notification-delivery"
)

func newPool(ctx context.Context, cfg dbConfig) (*pgxpool.Pool, error) {
	pool, err := pgxpool.New(ctx, cfg.dsn())
	if err != nil {
		return nil, fmt.Errorf("notification-dispatch-worker: create connection pool (%s): invalid configuration", cfg)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("notification-dispatch-worker: ping database (%s): %s", cfg, errorClass(err))
	}
	return pool, nil
}

var errInvalidTenantID = errors.New("tenant id is not a well-formed UUID")

// withTenantTx runs fn in one transaction as fddp_dispatch with SET LOCAL
// app.tenant_id = tenantID (the validated event tenant). The context is
// caller-set: RLS is defense in depth only (approved scope §8.1).
func withTenantTx(ctx context.Context, pool *pgxpool.Pool, timeout time.Duration, tenantID string, fn func(ctx context.Context, tx pgx.Tx) error) error {
	if !delivery.IsUUID(tenantID) {
		return errInvalidTenantID
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL app.tenant_id = '%s'", strings.ToLower(tenantID))); err != nil {
		return fmt.Errorf("set app.tenant_id: %w", err)
	}
	if err := fn(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}
	return nil
}

// errorClass describes err for logs without values.
func errorClass(err error) string {
	var pe *pgconn.PgError
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, errInvalidTenantID):
		return "malformed tenant id"
	case errors.As(err, &pe):
		return "database error (SQLSTATE " + pe.Code + ")"
	case pgconn.Timeout(err):
		return "timeout"
	}
	var ce *pgconn.ConnectError
	if errors.As(err, &ce) {
		return "connection failed"
	}
	var ir *invalidRecordError
	if errors.As(err, &ir) {
		return "invalid record: " + ir.reason
	}
	return "unexpected error"
}

type invalidRecordError struct{ reason string }

func (e *invalidRecordError) Error() string { return "invalid record: " + e.reason }

func invalidRecord(reason string) error { return &invalidRecordError{reason: reason} }

// classify follows ADR-0008 D15: invalid records and SQLSTATE classes 22,
// 23514 and 42501 are permanent (quarantined); everything else is retried.
func classify(err error) (retryable bool, reason string) {
	var inv *invalidRecordError
	if errors.As(err, &inv) {
		return false, inv.reason
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		switch {
		case strings.HasPrefix(pe.Code, "22"):
			return false, "data_exception " + pe.Code
		case pe.Code == "23514":
			return false, "check_violation 23514"
		case pe.Code == "42501":
			return false, "insufficient_privilege 42501"
		}
	}
	return true, ""
}

// insertQuarantine writes one append-only notification_quarantine row
// (source 'worker'); decoded ids are untrusted text.
func insertQuarantine(ctx context.Context, pool *pgxpool.Pool, topic string, partition int32, offset int64, reason string, value []byte, eventID, tenantID string) error {
	sum := sha256.Sum256(value)
	if len(reason) > 512 {
		reason = reason[:512]
	}
	if len(value) > 1<<20 {
		value = value[:1<<20]
	}
	_, err := pool.Exec(ctx, `SELECT notification_quarantine_add($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		quarantineSource, topic, partition, offset, reason, value, hex.EncodeToString(sum[:]), bound64(eventID), bound64(tenantID))
	return err
}

func bound64(s string) string {
	if len(s) > 64 {
		return s[:64]
	}
	return s
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
