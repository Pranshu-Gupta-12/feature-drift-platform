package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// store is the platform's own database, opened as its local owner: the sample
// workspace is set up like a test fixture, not through the API. fddp_demo is
// the seeder's own schema (what it has already done); no service reads it.
type store struct{ db *pgxpool.Pool }

const (
	invented      = "Sample model of the local demo. Every prediction is invented."
	insertModel   = `INSERT INTO models (id, tenant_id, name, description, owner_team) VALUES ($1, $2, $3, $4, 'demo') ON CONFLICT DO NOTHING`
	insertVersion = `INSERT INTO model_versions (id, model_id, tenant_id, version_label, feature_schema, prediction_schema, performance_spec, status)
	  VALUES ($1, $2, $3, 'v1', $4::jsonb, $5::jsonb, $6::jsonb, 'active') ON CONFLICT DO NOTHING`
)

// The rows of the sample workspace. The person is a pending invite for the demo
// user's e-mail: the first sign-in links it, as for anybody invited (ADR-0024).
// The channel is stored as verified: its address is the demo's own mailbox.
var sampleRows = []struct {
	sql  string
	args func(c config, keyHash string) []any
}{
	{`INSERT INTO tenants (id, name, tier, region) VALUES ($1, $2, 'free', 'local') ON CONFLICT DO NOTHING`,
		func(config, string) []any { return []any{tenantID, workspaceName} }},
	{`INSERT INTO users (id, tenant_id, email, role) VALUES ($1, $2, $3, 'owner') ON CONFLICT DO NOTHING`,
		func(c config, _ string) []any { return []any{userID, tenantID, c.email} }},
	{insertModel, func(config, string) []any { return []any{modelID, tenantID, modelName, invented} }},
	{insertVersion,
		func(config, string) []any {
			return []any{versionID, modelID, tenantID, featureSchema, predictionSchema, performanceSpec}
		}},
	{`INSERT INTO alert_rules (id, model_version_id, tenant_id, feature_name, metric_type, threshold, comparison, suppression_window)
	  VALUES ($1, $2, $3, 'amount', 'psi', 0.2, 'gt', '24h') ON CONFLICT DO NOTHING`,
		func(config, string) []any { return []any{ruleID, versionID, tenantID} }},
	{`INSERT INTO notification_channels (id, tenant_id, type, config, verified, verified_at)
	  VALUES ($1, $2, 'email', jsonb_build_object('recipient', $3::text), true, now()) ON CONFLICT DO NOTHING`,
		func(c config, _ string) []any { return []any{channelID, tenantID, c.email} }},
	{`INSERT INTO api_keys (id, tenant_id, hashed_key, scopes) VALUES ($1, $2, $3, '{ingest,query:read}')
	  ON CONFLICT (id) DO UPDATE SET hashed_key = EXCLUDED.hashed_key`,
		func(_ config, keyHash string) []any { return []any{keyID, tenantID, keyHash} }},
}

func openStore(ctx context.Context, dsn string) (*store, error) {
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, errors.New("the database settings are not valid") // the DSN holds the password
	}
	return &store{db}, until(ctx, 2*time.Minute, "the database", db.Ping)
}

func (s *store) makeWorkspace(ctx context.Context, c config, apiKey string) error {
	h := sha256.Sum256([]byte(apiKey)) // auth-middleware's HashAPIKey
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		for _, q := range []string{
			`CREATE SCHEMA IF NOT EXISTS fddp_demo`,
			`CREATE TABLE IF NOT EXISTS fddp_demo.done (step TEXT PRIMARY KEY, detail JSONB NOT NULL, at TIMESTAMPTZ NOT NULL DEFAULT now())`,
		} {
			if _, err := tx.Exec(ctx, q); err != nil {
				return err
			}
		}
		for i, r := range sampleRows {
			if _, err := tx.Exec(ctx, r.sql, r.args(c, hex.EncodeToString(h[:]))...); err != nil {
				return fmt.Errorf("sample row %d: %w", i, err)
			}
		}
		for _, m := range repairSamples {
			if _, err := tx.Exec(ctx, insertModel, m.modelID, tenantID, m.name, m.about+" "+invented); err != nil {
				return fmt.Errorf("%s: %w", m.name, err)
			}
			if _, err := tx.Exec(ctx, insertVersion, m.versionID, m.modelID, tenantID, m.features, m.outputs, m.spec); err != nil {
				return fmt.Errorf("version of %s: %w", m.name, err)
			}
		}
		return nil
	})
}

// written is what the seeder remembers about sample predictions in the queue.
type written struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
	Rows int       `json:"rows"`
	Last position  `json:"last"`
}

// done returns what step left behind, or nil if it has not finished yet.
func (s *store) done(ctx context.Context, step string) (*written, error) {
	var raw []byte
	err := s.db.QueryRow(ctx, `SELECT detail FROM fddp_demo.done WHERE step = $1`, step).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	w := new(written)
	return w, json.Unmarshal(raw, w)
}

func (s *store) finish(ctx context.Context, step string, w written) error {
	raw, err := json.Marshal(w)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `INSERT INTO fddp_demo.done (step, detail) VALUES ($1, $2::jsonb) ON CONFLICT DO NOTHING`, step, string(raw))
	return err
}

// makeBaseline asks for the sample version's baseline and waits until the
// baseline worker has read all of w from the archive. A baseline that holds
// less is taken back and made again.
func (s *store) makeBaseline(ctx context.Context, bucket string, w written) error {
	pointer := fmt.Sprintf("s3://%s/tenant_id=%s/date=%s/", bucket, tenantID, w.From.UTC().Format(time.DateOnly))
	for try := 1; ; try++ {
		var id string
		if err := s.db.QueryRow(ctx, `INSERT INTO baselines (model_version_id, tenant_id, type, reference_pointer)
			VALUES ($1, $2, 'static', $3) RETURNING id::text`, versionID, tenantID, pointer).Scan(&id); err != nil {
			return fmt.Errorf("make the baseline: %w", err)
		}
		var status, reason string
		var stats []byte
		err := until(ctx, 5*time.Minute, "the baseline worker", func(ctx context.Context) error {
			if err := s.db.QueryRow(ctx, `SELECT stats_status, coalesce(stats_error, ''), coalesce(computed_stats, '{}') FROM baselines WHERE id = $1`, id).
				Scan(&status, &reason, &stats); err != nil {
				return err
			}
			if status == "pending" {
				return errors.New("still pending")
			}
			return nil
		})
		if err != nil {
			return err
		}
		rows := rowsUsed(stats)
		if status == "ready" && rows >= w.Rows {
			return nil
		}
		if _, err := s.db.Exec(ctx, `DELETE FROM baselines WHERE id = $1`, id); err != nil {
			return err
		}
		if try == 5 {
			return fmt.Errorf("the baseline holds %d of %d rows (%s %s)", rows, w.Rows, status, reason)
		}
		log.Printf("the baseline holds %d of %d rows (%s %s); making it again", rows, w.Rows, status, reason)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Second):
		}
	}
}

// rowsUsed is how many rows a baseline's statistics hold: every sample row has
// every feature, so one feature's counts add up to them.
func rowsUsed(stats []byte) int {
	var s struct {
		Features map[string]struct {
			Counts json.RawMessage `json:"counts"`
		} `json:"features"`
	}
	if json.Unmarshal(stats, &s) != nil {
		return 0
	}
	n := 0.0
	for _, f := range s.Features {
		var list []float64
		var byName map[string]float64
		if json.Unmarshal(f.Counts, &list) != nil {
			_ = json.Unmarshal(f.Counts, &byName)
		}
		for _, c := range list {
			n += c
		}
		for _, c := range byName {
			n += c
		}
		break
	}
	return int(n)
}

func (s *store) alertOpen(ctx context.Context) error {
	var n int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM alerts WHERE alert_rule_id = $1`, ruleID).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return errors.New("no alert yet")
	}
	return nil
}
