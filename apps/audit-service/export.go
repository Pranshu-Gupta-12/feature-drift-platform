package main

// Task 36 (ADR-0026): the export worker and the wiring of the API. The
// worker logs in as fddp_audit_exporter, which has no table privilege: it
// only calls migration 0036's definer functions, each of which takes the
// tenant from the stored job. A job's rows (oldest first) become one JSON
// Lines file at exports/<tenant>/<job>.jsonl in the audit bucket; files are
// deleted when their 7 days are up.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
	rbacpolicy "github.com/feature-drift-platform/packages/rbac-policy"
)

const (
	exportBatch   = 500
	maxExportRows = 100000
)

// exportFuncs is the worker's view of the database (the definer functions).
type exportFuncs interface {
	Claim(ctx context.Context) (id, tenant string, ok bool, err error)
	Rows(ctx context.Context, job string, afterAt *time.Time, afterID *string, limit int) ([]map[string]any, error)
	Finish(ctx context.Context, job string, rows int, key string) error
	Fail(ctx context.Context, job, code string) error
	Expired(ctx context.Context, limit int) ([][2]string, error)
	MarkExpired(ctx context.Context, job string) error
}

type exportWorker struct {
	db    exportFuncs
	files fileStore
	poll  time.Duration
	logf  func(format string, args ...any)
}

func (w *exportWorker) run(ctx context.Context) error {
	for {
		worked, err := w.once(ctx)
		if err != nil {
			w.logf("audit-service: export worker: %s", errorClass(err))
		}
		if !worked {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(w.poll):
			}
		}
	}
}

// once handles one pending job (if any) and expires old files; worked
// reports whether a job was found.
func (w *exportWorker) once(ctx context.Context) (bool, error) {
	if err := w.expire(ctx); err != nil {
		return false, err
	}
	id, tenant, ok, err := w.db.Claim(ctx)
	if err != nil || !ok {
		return false, err
	}
	var buf bytes.Buffer
	n := 0
	var afterAt *time.Time
	var afterID *string
	for {
		rows, err := w.db.Rows(ctx, id, afterAt, afterID, exportBatch)
		if err != nil {
			return true, err // left running: reclaimed after 10 minutes
		}
		for _, row := range rows {
			line, err := json.Marshal(row)
			if err != nil {
				return true, w.db.Fail(ctx, id, "encoding_failed")
			}
			buf.Write(line)
			buf.WriteByte('\n')
			n++
		}
		if n > maxExportRows {
			w.logf("audit-service: export %s: more than %d rows", id, maxExportRows)
			return true, w.db.Fail(ctx, id, "too_many_rows")
		}
		if len(rows) < exportBatch {
			break
		}
		last := rows[len(rows)-1]
		at, _ := last["created_at"].(time.Time)
		lid, _ := last["id"].(string)
		afterAt, afterID = &at, &lid
	}
	key := fmt.Sprintf("exports/%s/%s.jsonl", tenant, id)
	if err := w.files.PutFile(ctx, key, buf.Bytes(), "application/x-ndjson"); err != nil {
		return true, err
	}
	if err := w.db.Finish(ctx, id, n, key); err != nil {
		return true, err
	}
	w.logf("audit-service: export %s completed (%d rows)", id, n)
	return true, nil
}

func (w *exportWorker) expire(ctx context.Context) error {
	jobs, err := w.db.Expired(ctx, 100)
	if err != nil {
		return err
	}
	for _, j := range jobs {
		if j[1] != "" {
			if err := w.files.Delete(ctx, j[1]); err != nil {
				return err
			}
		}
		if err := w.db.MarkExpired(ctx, j[0]); err != nil {
			return err
		}
	}
	return nil
}

// pgxExportFuncs calls the definer functions as fddp_audit_exporter.
type pgxExportFuncs struct{ pool *pgxpool.Pool }

func (p *pgxExportFuncs) Claim(ctx context.Context) (string, string, bool, error) {
	var id, tenant string
	err := p.pool.QueryRow(ctx, `SELECT id::text, tenant_id::text FROM audit_export_claim()`).Scan(&id, &tenant)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", false, nil
	}
	return id, tenant, err == nil, err
}

func (p *pgxExportFuncs) Rows(ctx context.Context, job string, afterAt *time.Time, afterID *string, limit int) ([]map[string]any, error) {
	rows, err := p.pool.Query(ctx, `SELECT id::text, event_id::text, action, resource_type, resource_id, summary,
	       actor_id::text, actor_subject, actor_type, event_ref, payload_sha256, occurred_at, created_at
	  FROM audit_export_rows($1::uuid, $2, $3::uuid, $4)`, job, afterAt, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var id, ref, summary string
		var eventID, action, rtype, rid, actorID, subject, atype, sha *string
		var occurred *time.Time
		var created time.Time
		if err := rows.Scan(&id, &eventID, &action, &rtype, &rid, &summary, &actorID, &subject, &atype, &ref, &sha, &occurred, &created); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{"id": id, "event_id": eventID, "action": action, "resource_type": rtype,
			"resource_id": rid, "summary": summary, "actor_id": actorID, "actor_subject": subject, "actor_type": atype,
			"event_ref": ref, "payload_sha256": sha, "occurred_at": timeText(occurred), "created_at": created.UTC()})
	}
	return out, rows.Err()
}

func (p *pgxExportFuncs) Finish(ctx context.Context, job string, n int, key string) error {
	_, err := p.pool.Exec(ctx, `SELECT audit_export_finish($1::uuid, $2, $3)`, job, n, key)
	return err
}

func (p *pgxExportFuncs) Fail(ctx context.Context, job, code string) error {
	_, err := p.pool.Exec(ctx, `SELECT audit_export_fail($1::uuid, $2)`, job, code)
	return err
}

func (p *pgxExportFuncs) Expired(ctx context.Context, limit int) ([][2]string, error) {
	rows, err := p.pool.Query(ctx, `SELECT id::text, coalesce(object_key, '') FROM audit_export_expired($1)`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][2]string
	for rows.Next() {
		var j [2]string
		if err := rows.Scan(&j[0], &j[1]); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func (p *pgxExportFuncs) MarkExpired(ctx context.Context, job string) error {
	_, err := p.pool.Exec(ctx, `SELECT audit_export_mark_expired($1::uuid)`, job)
	return err
}

// addExportLoops wires the API and the export worker (Task 36). The
// returned closers close their pools after the loops stop.
func addExportLoops(ctx context.Context, cfg config, startup func() (context.Context, context.CancelFunc), loops *[]func(context.Context) error) ([]func(), error) {
	var closers []func()
	store := newS3Store(cfg, &http.Client{Timeout: cfg.UploadTimeout}, 0)
	if cfg.ExportEnabled {
		sctx, cancel := startup()
		pool, err := newPool(sctx, cfg.ExporterDB)
		if err == nil {
			_, err = store.EnsureBucket(sctx)
		}
		cancel()
		if err != nil {
			return closers, fmt.Errorf("export worker: %s", errorClass(err))
		}
		closers = append(closers, pool.Close)
		w := &exportWorker{db: &pgxExportFuncs{pool: pool}, files: store, poll: cfg.ExportPollInterval, logf: log.Printf}
		*loops = append(*loops, w.run)
	}
	if cfg.APIEnabled {
		sctx, cancel := startup()
		defer cancel()
		pool, err := newPool(sctx, cfg.APIDB)
		if err != nil {
			return closers, err
		}
		closers = append(closers, pool.Close)
		authn, err := authmiddleware.NewOIDCAuthenticator(sctx, authmiddleware.OIDCConfig{
			IssuerURL: cfg.OIDCIssuerURL, ClientID: cfg.OIDCClientID,
			TenantClaim: cfg.OIDCTenantClaim, RoleClaim: cfg.OIDCRoleClaim, ScopeClaim: "scope",
		})
		if err != nil {
			return closers, fmt.Errorf("API: OIDC discovery failed: %s", errorClass(err))
		}
		policy, err := rbacpolicy.Load()
		if err != nil {
			return closers, fmt.Errorf("API: load RBAC policy: %w", err)
		}
		h := newAPIHandlers(newPgxAuditRepo(pool), policy, store)
		srv := &http.Server{
			Addr:              ":" + cfg.APIPort,
			Handler:           newAPIServer(h, authmiddleware.RequireActiveTenant(authn, pool)),
			ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 120 * time.Second, IdleTimeout: 60 * time.Second,
		}
		*loops = append(*loops, func(ctx context.Context) error {
			errCh := make(chan error, 1)
			go func() { errCh <- srv.ListenAndServe() }()
			log.Printf("audit-service: API listening on %s", srv.Addr)
			select {
			case err := <-errCh:
				if errors.Is(err, http.ErrServerClosed) {
					return nil
				}
				return err
			case <-ctx.Done():
				sctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				return srv.Shutdown(sctx)
			}
		})
	}
	_ = ctx
	return closers, nil
}
