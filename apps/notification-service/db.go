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

	"github.com/feature-drift-platform/packages/audit"
	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
	delivery "github.com/feature-drift-platform/packages/notification-delivery"
)

// newPool connects and pings. Errors name host, database and role only —
// never the DSN, the password or the driver's text.
func newPool(ctx context.Context, cfg dbConfig) (*pgxpool.Pool, error) {
	pool, err := pgxpool.New(ctx, cfg.dsn())
	if err != nil {
		return nil, fmt.Errorf("notification-service: create connection pool (%s): invalid configuration", cfg)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("notification-service: ping database (%s): %s", cfg, errorClass(err))
	}
	return pool, nil
}

var errInvalidTenantID = errors.New("tenant id is not a well-formed UUID")

// withTenantTx runs fn in one transaction whose app.tenant_id is tenantID.
// SET does not accept bind parameters, so the tenant is interpolated only
// after it has been proven to be a UUID (hex digits and hyphens only).
//
// The tenant context is caller-set: RLS is defense in depth and does not
// prevent tenant spoofing by code that passes the wrong tenant (approved
// scope §8.1). Callers take the tenant only from the verified OIDC
// principal (API) or the validated event metadata (router).
//
// Task 25 (ADR-0015): the channel API's transactions present the gateway's
// assertion for this login (authmiddleware.BeginTx); the router's
// (withEventTenantTx) have no request and keep app.tenant_id, as its own
// login fddp_notification_router (migration 0026, owner decision A2).
func withTenantTx(ctx context.Context, pool *pgxpool.Pool, timeout time.Duration, tenantID string, fn func(ctx context.Context, tx pgx.Tx) error) error {
	return runTenantTx(ctx, timeout, tenantID, func(ctx context.Context) (pgx.Tx, error) {
		return authmiddleware.BeginTx(ctx, pool, strings.ToLower(tenantID), pgx.TxOptions{})
	}, fn)
}

// withEventTenantTx is withTenantTx for the router: no assertion.
func withEventTenantTx(ctx context.Context, pool *pgxpool.Pool, timeout time.Duration, tenantID string, fn func(ctx context.Context, tx pgx.Tx) error) error {
	return runTenantTx(ctx, timeout, tenantID, func(ctx context.Context) (pgx.Tx, error) { return pool.Begin(ctx) }, fn)
}

func runTenantTx(ctx context.Context, timeout time.Duration, tenantID string, begin func(context.Context) (pgx.Tx, error), fn func(ctx context.Context, tx pgx.Tx) error) error {
	if !delivery.IsUUID(tenantID) {
		return errInvalidTenantID
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tx, err := begin(ctx)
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

// errorClass describes err for logs without values that may carry request
// content: database errors become their SQLSTATE, audit errors their
// class, network errors a fixed word.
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
	case errors.Is(err, audit.ErrInvalidEvent):
		return "audit: invalid event"
	case errors.Is(err, audit.ErrTenantMismatch):
		return "audit: tenant mismatch"
	case errors.Is(err, audit.ErrWrite) && errors.As(err, &pe):
		return "audit: write failed (SQLSTATE " + pe.Code + ")"
	case errors.Is(err, audit.ErrWrite):
		return "audit: write failed"
	case errors.Is(err, delivery.ErrSecretUnavailable):
		return "secret unavailable"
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

// invalidRecordError marks a record that can never be processed; it is
// quarantined, never retried.
type invalidRecordError struct{ reason string }

func (e *invalidRecordError) Error() string { return "invalid record: " + e.reason }

func invalidRecord(reason string) error { return &invalidRecordError{reason: reason} }

// classify follows ADR-0008 D15: invalid records and SQLSTATE classes 22,
// 23514 and 42501 are permanent (quarantined); everything else, including
// every audit write failure, is retried and never quarantined.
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
// through notification_quarantine_add (0031; no tenant context: the decoded
// ids are untrusted text and never used for access control). A redelivered
// record is recorded once.
func insertQuarantine(ctx context.Context, pool *pgxpool.Pool, source, topic string, partition int32, offset int64, reason string, value []byte, eventID, tenantID string) error {
	sum := sha256.Sum256(value)
	if len(reason) > 512 {
		reason = reason[:512]
	}
	if len(value) > 1<<20 {
		value = value[:1<<20]
	}
	_, err := pool.Exec(ctx, `SELECT notification_quarantine_add($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		source, topic, partition, offset, reason, value, hex.EncodeToString(sum[:]), bound64(eventID), bound64(tenantID))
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

// refuseCutOverRouterLogin stops the router from starting as a login that
// is cut over to tenant assertions (migration 0026's tenant_assertion
// policies): it has no request to take an assertion from, so it would see
// no alert and quarantine every event as unknown. Before 0026 the policy
// does not exist and nothing is refused.
func refuseCutOverRouterLogin(ctx context.Context, pool *pgxpool.Pool, login string) error {
	var cutOver bool
	err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_policies
		WHERE policyname = 'tenant_assertion' AND session_user = ANY (roles))`).Scan(&cutOver)
	if err != nil {
		return fmt.Errorf("notification-service: check the router's login (%s): %s", login, errorClass(err))
	}
	if cutOver {
		return fmt.Errorf("notification-service: the router cannot run as %s, which needs tenant assertions (migration 0026); set NOTIFICATION_ROUTER_POSTGRES_USER to the router's own login (fddp_notification_router)", login)
	}
	return nil
}
