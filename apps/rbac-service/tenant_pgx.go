package main

// Task 35 (ADR-0025): workspace settings and API keys as fddp_rbac
// (migration 0035: UPDATE of tenants.name and retention_policy; SELECT,
// INSERT and UPDATE of api_keys.revoked_at), in the tenant transaction, each
// change audited in the same transaction. No key or hash is ever audited.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

func scanTenant(row pgx.Row) (*Tenant, error) {
	var t Tenant
	var rp []byte
	if err := row.Scan(&t.ID, &t.Name, &t.Tier, &t.Region, &rp); err != nil {
		return nil, err
	}
	t.RetentionPolicy = json.RawMessage(rp)
	return &t, nil
}

const tenantSelect = `SELECT id::text, name, tier, region, retention_policy FROM tenants WHERE id = $1::uuid`

func (r *pgxRepository) GetTenant(ctx context.Context, p *authmiddleware.Principal) (*Tenant, error) {
	var out *Tenant
	err := r.withTenantTx(ctx, p.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		t, err := scanTenant(tx.QueryRow(ctx, tenantSelect, p.TenantID))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrTenantNotFound
		}
		if err != nil {
			return fmt.Errorf("rbac-service: read tenant: %w", err)
		}
		out = t
		return nil
	})
	return out, err
}

// tenantAudit holds the changed settings only (before and after carry the
// same fields).
func tenantAudit(name *string, rp json.RawMessage) map[string]any {
	m := map[string]any{}
	if name != nil {
		m["name"] = *name
	}
	if rp != nil {
		m["retention_policy"] = rp
	}
	return m
}

func sameJSON(a, b json.RawMessage) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && fmt.Sprint(x) == fmt.Sprint(y)
}

func (r *pgxRepository) UpdateTenant(ctx context.Context, p *authmiddleware.Principal, c TenantChange) (*Tenant, error) {
	var out *Tenant
	err := r.withTenantTx(ctx, p.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		cur, err := scanTenant(tx.QueryRow(ctx, tenantSelect+` FOR UPDATE`, p.TenantID))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrTenantNotFound
		}
		if err != nil {
			return fmt.Errorf("rbac-service: lock tenant: %w", err)
		}
		var beforeName, afterName *string
		var beforeRP, afterRP json.RawMessage
		if c.Name != nil && *c.Name != cur.Name {
			beforeName, afterName = &cur.Name, c.Name
		}
		if c.RetentionPolicy != nil && !sameJSON(c.RetentionPolicy, cur.RetentionPolicy) {
			beforeRP, afterRP = cur.RetentionPolicy, c.RetentionPolicy
		}
		if afterName == nil && afterRP == nil {
			out = cur
			return nil
		}
		t, err := scanTenant(tx.QueryRow(ctx, `UPDATE tenants
			   SET name = coalesce($2, name), retention_policy = coalesce($3::jsonb, retention_policy)
			 WHERE id = $1::uuid
			RETURNING id::text, name, tier, region, retention_policy`, p.TenantID, afterName, nullableJSON(afterRP)))
		if err != nil {
			return fmt.Errorf("rbac-service: update tenant: %w", err)
		}
		e := tenantAudit(beforeName, beforeRP)
		a := tenantAudit(afterName, afterRP)
		if err := r.recordOn(ctx, tx, p, "tenant", "tenant.updated", "Workspace settings updated", p.TenantID, e, a); err != nil {
			return err
		}
		out = t
		return nil
	})
	return out, err
}

func nullableJSON(b json.RawMessage) *string {
	if b == nil {
		return nil
	}
	s := string(b)
	return &s
}

// recordOn writes one audit event of any resource type inside tx.
func (r *pgxRepository) recordOn(ctx context.Context, tx pgx.Tx, p *authmiddleware.Principal, resourceType, action, summary, id string, before, after any) error {
	return r.recordType(ctx, tx, p, resourceType, action, summary, id, before, after)
}

type apiKeyCreatedAudit struct {
	ID          string  `json:"id"`
	Scopes      string  `json:"scopes"`
	RotatedFrom *string `json:"rotated_from"`
}

type revokedAtAudit struct {
	RevokedAt *string `json:"revoked_at"`
}

func rfc3339(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format(time.RFC3339Nano)
	return &s
}

func (r *pgxRepository) insertKey(ctx context.Context, tx pgx.Tx, p *authmiddleware.Principal, k newKey, rotatedFrom *string) (string, error) {
	var id string
	if err := tx.QueryRow(ctx, `INSERT INTO api_keys (tenant_id, hashed_key, scopes) VALUES ($1::uuid, $2, $3) RETURNING id::text`,
		p.TenantID, k.Hash, k.Scopes).Scan(&id); err != nil {
		return "", fmt.Errorf("rbac-service: insert API key: %w", err)
	}
	a := apiKeyCreatedAudit{ID: id, Scopes: strings.Join(k.Scopes, " "), RotatedFrom: rotatedFrom}
	summary := "API key created"
	if rotatedFrom != nil {
		summary = "API key created by rotation"
	}
	if err := r.recordOn(ctx, tx, p, "api_key", "api_key.created", summary, id, nil, a); err != nil {
		return "", err
	}
	return id, nil
}

func (r *pgxRepository) CreateApiKey(ctx context.Context, p *authmiddleware.Principal, k newKey) (string, error) {
	var id string
	err := r.withTenantTx(ctx, p.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		id, err = r.insertKey(ctx, tx, p, k, nil)
		return err
	})
	return id, err
}

// lockKey locks the key row of the transaction's tenant; active reports
// whether it has no revoked_at at all (neither revoked nor rotating).
func lockKey(ctx context.Context, tx pgx.Tx, tenantID, id string) ([]string, *time.Time, bool, error) {
	var scopes []string
	var revokedAt *time.Time
	var past bool
	err := tx.QueryRow(ctx, `SELECT scopes, revoked_at, coalesce(revoked_at <= now(), false)
		  FROM api_keys WHERE id = $1::uuid AND tenant_id = $2::uuid FOR UPDATE`, id, tenantID).Scan(&scopes, &revokedAt, &past)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, false, ErrKeyNotFound
	}
	if err != nil {
		return nil, nil, false, fmt.Errorf("rbac-service: lock API key: %w", err)
	}
	return scopes, revokedAt, past, nil
}

func (r *pgxRepository) RotateApiKey(ctx context.Context, p *authmiddleware.Principal, oldID string, k newKey, window time.Duration) (string, []string, time.Time, error) {
	var newID string
	var scopes []string
	var until time.Time
	err := r.withTenantTx(ctx, p.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		s, revokedAt, _, err := lockKey(ctx, tx, p.TenantID, oldID)
		if err != nil {
			return err
		}
		if revokedAt != nil {
			return ErrKeyNotActive
		}
		scopes = s
		k.Scopes = s
		if newID, err = r.insertKey(ctx, tx, p, k, &oldID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `UPDATE api_keys SET revoked_at = now() + make_interval(secs => $2)
			 WHERE id = $1::uuid RETURNING revoked_at`, oldID, window.Seconds()).Scan(&until); err != nil {
			return fmt.Errorf("rbac-service: set rotation window: %w", err)
		}
		return r.recordOn(ctx, tx, p, "api_key", "api_key.rotated", "API key rotated", oldID,
			revokedAtAudit{}, revokedAtAudit{RevokedAt: rfc3339(&until)})
	})
	return newID, scopes, until, err
}

func (r *pgxRepository) RevokeApiKey(ctx context.Context, p *authmiddleware.Principal, id string) error {
	return r.withTenantTx(ctx, p.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		_, revokedAt, past, err := lockKey(ctx, tx, p.TenantID, id)
		if err != nil {
			return err
		}
		if past {
			return nil // already revoked: nothing to do, no audit
		}
		var now time.Time
		if err := tx.QueryRow(ctx, `UPDATE api_keys SET revoked_at = now() WHERE id = $1::uuid RETURNING revoked_at`, id).Scan(&now); err != nil {
			return fmt.Errorf("rbac-service: revoke API key: %w", err)
		}
		return r.recordOn(ctx, tx, p, "api_key", "api_key.revoked", "API key revoked", id,
			revokedAtAudit{RevokedAt: rfc3339(revokedAt)}, revokedAtAudit{RevokedAt: rfc3339(&now)})
	})
}
