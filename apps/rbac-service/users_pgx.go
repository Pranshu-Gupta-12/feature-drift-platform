package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/feature-drift-platform/packages/audit"
	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// pgxRepository: the users table as fddp_rbac (migration 0034), in the
// tenant transaction every request-path service uses (assertion, then
// row-level security), with each change audited in the same transaction.
type pgxRepository struct {
	pool      *pgxpool.Pool
	audit     audit.Writer
	txTimeout time.Duration
}

const defaultTxTimeout = 10 * time.Second

func newPgxRepository(pool *pgxpool.Pool, w audit.Writer) *pgxRepository {
	return &pgxRepository{pool: pool, audit: w, txTimeout: defaultTxTimeout}
}

var errInvalidTenantID = errors.New("tenant id is not a well-formed UUID")

// withTenantTx: begin (with the gateway's assertion for fddp_rbac, the
// database binds the verified tenant first), SET LOCAL app.tenant_id (the
// id is proven to be a UUID before it is interpolated), fn, commit.
func (r *pgxRepository) withTenantTx(ctx context.Context, tenantID string, fn func(ctx context.Context, tx pgx.Tx) error) error {
	if !isValidUUID(tenantID) {
		return fmt.Errorf("rbac-service: %w", errInvalidTenantID)
	}
	ctx, cancel := context.WithTimeout(ctx, r.txTimeout)
	defer cancel()
	tx, err := authmiddleware.BeginTx(ctx, r.pool, tenantID, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("rbac-service: begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL app.tenant_id = '%s'", tenantID)); err != nil {
		return fmt.Errorf("rbac-service: set app.tenant_id: %w", err)
	}
	if err := fn(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("rbac-service: commit transaction: %w", err)
	}
	return nil
}

// userAudit is the payload of user.created and user.deleted (packages/audit
// allowlist): no e-mail, no SSO subject.
type userAudit struct {
	ID     string `json:"id"`
	Role   string `json:"role"`
	Status string `json:"status"`
}

type roleAudit struct {
	Role string `json:"role"`
}

func (r *pgxRepository) record(ctx context.Context, tx pgx.Tx, p *authmiddleware.Principal, action, summary, id string, before, after any) error {
	return r.recordType(ctx, tx, p, "user", action, summary, id, before, after)
}

// recordType writes one audit event of resourceType inside tx; the tenant
// and actor come only from the authenticated principal.
func (r *pgxRepository) recordType(ctx context.Context, tx pgx.Tx, p *authmiddleware.Principal, resourceType, action, summary, id string, before, after any) error {
	e := audit.Event{Action: action, ResourceType: resourceType, ResourceID: id, Summary: summary}
	var err error
	if before != nil {
		if e.Before, err = json.Marshal(before); err != nil {
			return err
		}
	}
	if after != nil {
		if e.After, err = json.Marshal(after); err != nil {
			return err
		}
	}
	if _, err := r.audit.Record(ctx, tx, audit.Principal{TenantID: p.TenantID, Subject: p.Subject, AuthMethod: p.AuthMethod}, e); err != nil {
		return fmt.Errorf("rbac-service: audit: %w", err)
	}
	return nil
}

func status(subject *string) string {
	if subject == nil || *subject == "" {
		return statusInvited
	}
	return statusActive
}

// Invite inserts a pending user (no SSO subject) of the caller's tenant.
func (r *pgxRepository) Invite(ctx context.Context, p *authmiddleware.Principal, email, role string) (*User, error) {
	var out *User
	err := r.withTenantTx(ctx, p.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		u := User{TenantID: p.TenantID, Email: email, Role: role, Status: statusInvited}
		err := tx.QueryRow(ctx, `INSERT INTO users (tenant_id, email, role) VALUES ($1::uuid, $2, $3) RETURNING id::text`,
			p.TenantID, email, role).Scan(&u.ID)
		var pe *pgconn.PgError
		if errors.As(err, &pe) && pe.Code == "23505" {
			return ErrUserExists
		}
		if err != nil {
			return fmt.Errorf("rbac-service: insert user: %w", err)
		}
		if err := r.record(ctx, tx, p, "user.created", "User invited", u.ID, nil, userAudit{ID: u.ID, Role: role, Status: statusInvited}); err != nil {
			return err
		}
		out = &u
		return nil
	})
	return out, err
}

// lockUser locks the user row of the transaction's tenant.
func lockUser(ctx context.Context, tx pgx.Tx, tenantID, userID string) (*User, *string, error) {
	u := User{ID: userID, TenantID: tenantID}
	var subject *string
	err := tx.QueryRow(ctx, `SELECT email, role, sso_subject FROM users WHERE id = $1::uuid AND tenant_id = $2::uuid FOR UPDATE`,
		userID, tenantID).Scan(&u.Email, &u.Role, &subject)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, ErrUserNotFound
	}
	if err != nil {
		return nil, nil, fmt.Errorf("rbac-service: lock user: %w", err)
	}
	u.Status = status(subject)
	return &u, subject, nil
}

// otherOwners locks every owner row of the tenant except userID and counts
// them: two requests demoting or removing the last two owners serialize
// here, and the second one sees one owner left.
func otherOwners(ctx context.Context, tx pgx.Tx, tenantID, userID string) (int, error) {
	rows, err := tx.Query(ctx, `SELECT id FROM users WHERE tenant_id = $1::uuid AND role = 'owner' AND id <> $2::uuid FOR UPDATE`, tenantID, userID)
	if err != nil {
		return 0, fmt.Errorf("rbac-service: lock owners: %w", err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		n++
	}
	return n, rows.Err()
}

// UpdateRole changes a user's role. Demoting the tenant's last owner is
// refused; the same role is a no-op (no audit, no identity call).
func (r *pgxRepository) UpdateRole(ctx context.Context, p *authmiddleware.Principal, userID, role string, sync identitySync) (*User, error) {
	var out *User
	err := r.withTenantTx(ctx, p.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		u, subject, err := lockUser(ctx, tx, p.TenantID, userID)
		if err != nil {
			return err
		}
		if u.Role == role {
			out = u
			return nil
		}
		if u.Role == "owner" {
			n, err := otherOwners(ctx, tx, p.TenantID, userID)
			if err != nil {
				return err
			}
			if n == 0 {
				return ErrLastOwner
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE users SET role = $2 WHERE id = $1::uuid`, userID, role); err != nil {
			return fmt.Errorf("rbac-service: update role: %w", err)
		}
		if err := r.record(ctx, tx, p, "user.role_changed", "User role changed", userID, roleAudit{u.Role}, roleAudit{role}); err != nil {
			return err
		}
		if subject != nil && sync != nil {
			if err := sync(ctx, *subject); err != nil {
				return err
			}
		}
		u.Role = role
		out = u
		return nil
	})
	return out, err
}

// Delete removes a user. Removing the tenant's last owner is refused.
func (r *pgxRepository) Delete(ctx context.Context, p *authmiddleware.Principal, userID string, sync identitySync) error {
	return r.withTenantTx(ctx, p.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		u, subject, err := lockUser(ctx, tx, p.TenantID, userID)
		if err != nil {
			return err
		}
		if u.Role == "owner" {
			n, err := otherOwners(ctx, tx, p.TenantID, userID)
			if err != nil {
				return err
			}
			if n == 0 {
				return ErrLastOwner
			}
		}
		if _, err := tx.Exec(ctx, `DELETE FROM users WHERE id = $1::uuid`, userID); err != nil {
			return fmt.Errorf("rbac-service: delete user: %w", err)
		}
		if err := r.record(ctx, tx, p, "user.deleted", "User removed", userID, userAudit{ID: userID, Role: u.Role, Status: u.Status}, nil); err != nil {
			return err
		}
		if subject != nil && sync != nil {
			return sync(ctx, *subject)
		}
		return nil
	})
}

// SignIn runs migration 0034's rbac_sign_in (a definer function: this is
// the one step before a tenant is known).
func (r *pgxRepository) SignIn(ctx context.Context, subject, email string, emailVerified bool, name string) (*SignInResult, error) {
	ctx, cancel := context.WithTimeout(ctx, r.txTimeout)
	defer cancel()
	var res SignInResult
	err := r.pool.QueryRow(ctx, `SELECT user_id::text, tenant_id::text, role, created FROM rbac_sign_in($1, $2, $3, $4)`,
		subject, email, emailVerified, name).Scan(&res.UserID, &res.TenantID, &res.Role, &res.Created)
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		switch pe.Code {
		case "28000":
			return nil, ErrEmailNotVerified
		case "42501":
			return nil, ErrNoAccess
		}
	}
	if err != nil {
		return nil, fmt.Errorf("rbac-service: sign-in: %w", err)
	}
	return &res, nil
}

// safeError describes err for operational logs without request content:
// database errors become their SQLSTATE, audit errors their class.
func safeError(err error) string {
	var pe *pgconn.PgError
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, errInvalidTenantID):
		return "malformed tenant claim"
	case errors.Is(err, ErrIdentity):
		// The text is built only from the step, the HTTP method and status
		// and Keycloak's sanitized error code (keycloak.go): no secret,
		// token, subject or e-mail (r55: run #55 could not tell which call failed).
		return err.Error()
	case errors.Is(err, audit.ErrInvalidEvent):
		return "audit: invalid event"
	case errors.Is(err, audit.ErrTenantMismatch):
		return "audit: tenant mismatch"
	case errors.Is(err, audit.ErrWrite) && errors.As(err, &pe):
		return "audit: write failed (SQLSTATE " + pe.Code + ")"
	case errors.Is(err, audit.ErrWrite):
		return "audit: write failed"
	case errors.As(err, &pe):
		return "database error (SQLSTATE " + pe.Code + ")"
	case pgconn.Timeout(err):
		return "timeout"
	}
	var ce *pgconn.ConnectError
	if errors.As(err, &ce) {
		return "connection failed"
	}
	return "unexpected error"
}
