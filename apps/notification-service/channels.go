package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/feature-drift-platform/packages/audit"
	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
	delivery "github.com/feature-drift-platform/packages/notification-delivery"
)

// Channel types. slack and pagerduty are Task 21 (ADR-0011): their
// credential (the Slack incoming-webhook URL, the PagerDuty routing key) is
// sealed in secret_ciphertext and never stored in config.
const (
	typeEmail     = "email"
	typeWebhook   = "webhook"
	typeSlack     = "slack"
	typePagerDuty = "pagerduty"
)

// verification_basis values (Task 21 §8.1): response-only, derived from the
// type, present for verified slack and pagerduty channels only.
const (
	basisSlackTestMessage   = "slack_test_message"
	basisAdminConfirmation  = "administrative_confirmation"
	pagerDutyIntegrationTag = "events_v2"
)

// Email verification limits (OD-7, approved scope §5.3).
const (
	codeTTL         = 15 * time.Minute
	codeMaxAttempts = 5
	codeResendAfter = 60 * time.Second
)

var (
	errChannelNotFound = errors.New("notification channel not found")
	errChannelDisabled = errors.New("notification channel is disabled")
	errResendTooSoon   = errors.New("verification code requested too recently")
	errNoPendingCode   = errors.New("no pending verification code")
	errCodeExpired     = errors.New("verification code expired")
	errCodeExhausted   = errors.New("verification code attempts exhausted")
	errInvalidCode     = errors.New("invalid verification code")
)

// channel is a notification_channels row as the service uses it. Its
// configuration and secret material never leave the service except as the
// redacted view (redactedConfig) or, for the signing secret, exactly once
// in the create response.
type channel struct {
	ID         string
	TenantID   string
	Type       string
	Config     channelConfig
	Verified   bool
	VerifiedAt *time.Time
	DisabledAt *time.Time
	CreatedAt  time.Time

	SecretCiphertext []byte
	SecretKeyID      string

	CodeHash      []byte
	CodeExpiresAt *time.Time
	CodeAttempts  int
	CodeSentAt    *time.Time
}

// channelConfig is the stored config JSONB: exactly one key per type.
type channelConfig struct {
	Recipient string `json:"recipient,omitempty"`
	URL       string `json:"url,omitempty"`
	// URLHost is the lower-case host of a Slack channel's webhook URL: the
	// only non-secret part of that URL (OD-12 A). PagerDuty stores {}.
	URLHost string `json:"url_host,omitempty"`
}

// redactedConfig is the only configuration view the API returns.
func (c *channel) redactedConfig() map[string]string {
	switch c.Type {
	case typeEmail:
		return map[string]string{"recipient_masked": delivery.MaskEmail(c.Config.Recipient)}
	case typeWebhook:
		host := ""
		if u, err := url.Parse(c.Config.URL); err == nil {
			host = u.Hostname()
		}
		return map[string]string{"url_host": host}
	case typeSlack:
		return map[string]string{"url_host": c.Config.URLHost}
	case typePagerDuty:
		return map[string]string{"integration": pagerDutyIntegrationTag}
	}
	return map[string]string{}
}

// verificationBasis is derived from the type (never stored).
func (c *channel) verificationBasis() string {
	if !c.Verified {
		return ""
	}
	switch c.Type {
	case typeSlack:
		return basisSlackTestMessage
	case typePagerDuty:
		return basisAdminConfirmation
	}
	return ""
}

// channelView is the redacted API representation (OpenAPI
// NotificationChannel).
type channelView struct {
	ID        string            `json:"id"`
	Type      string            `json:"type"`
	Verified  bool              `json:"verified"`
	Disabled  bool              `json:"disabled"`
	CreatedAt string            `json:"created_at"`
	Config    map[string]string `json:"config"`
	// VerificationBasis: slack and pagerduty only (absent for email and
	// webhook, so Task 20 responses are unchanged).
	VerificationBasis string `json:"verification_basis,omitempty"`
}

func (c *channel) view() channelView {
	return channelView{ID: c.ID, Type: c.Type, Verified: c.Verified, Disabled: c.DisabledAt != nil,
		CreatedAt: c.CreatedAt.UTC().Format(time.RFC3339), Config: c.redactedConfig(), VerificationBasis: c.verificationBasis()}
}

// ---- audit DTOs (packages/audit allowlist for notification_channel) ----

type channelCreatedAudit struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	Verified  bool   `json:"verified"`
	Disabled  bool   `json:"disabled"`
	CreatedAt string `json:"created_at"`
}

type channelVerifiedAudit struct {
	Verified   bool    `json:"verified"`
	VerifiedAt *string `json:"verified_at"`
}

type channelDisabledAudit struct {
	DisabledAt *string `json:"disabled_at"`
}

func rfc3339(t time.Time) *string {
	s := t.UTC().Format(time.RFC3339Nano)
	return &s
}

// repository is the PostgreSQL side of the channel API. Every method is
// one or two short transactions as fddp_notification with app.tenant_id from the
// principal; none performs network I/O (sends happen between transactions
// in the handlers).
type repository struct {
	pool    *pgxpool.Pool
	audit   audit.Writer
	timeout time.Duration
}

func (r *repository) record(ctx context.Context, tx pgx.Tx, p *authmiddleware.Principal, action, summary, id string, before, after any) error {
	e := audit.Event{Action: action, ResourceType: channelResource, ResourceID: id, Summary: summary}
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
		return fmt.Errorf("audit: %w", err)
	}
	return nil
}

const channelColumns = `id::text, tenant_id::text, type, config, verified, verified_at, disabled_at, created_at,
	secret_ciphertext, coalesce(secret_key_id, ''), verification_code_hash, verification_expires_at,
	verification_attempts, last_code_sent_at`

func scanChannel(row pgx.Row) (*channel, error) {
	var c channel
	var cfg []byte
	err := row.Scan(&c.ID, &c.TenantID, &c.Type, &cfg, &c.Verified, &c.VerifiedAt, &c.DisabledAt, &c.CreatedAt,
		&c.SecretCiphertext, &c.SecretKeyID, &c.CodeHash, &c.CodeExpiresAt, &c.CodeAttempts, &c.CodeSentAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errChannelNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(cfg, &c.Config); err != nil {
		return nil, fmt.Errorf("stored config: %w", err)
	}
	return &c, nil
}

// Create is Tx C: insert the channel (with the secret ciphertext for a
// webhook) and its audit record; the caller reveals the secret only after
// this returns nil (i.e. after COMMIT).
func (r *repository) Create(ctx context.Context, p *authmiddleware.Principal, c *channel) error {
	cfg, err := json.Marshal(c.Config)
	if err != nil {
		return err
	}
	return withTenantTx(ctx, r.pool, r.timeout, p.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		var keyID *string
		if c.SecretKeyID != "" {
			keyID = &c.SecretKeyID
		}
		if err := tx.QueryRow(ctx, `INSERT INTO notification_channels (id, tenant_id, type, config, verified, secret_ciphertext, secret_key_id)
			VALUES ($1::uuid, $2::uuid, $3, $4::jsonb, false, $5, $6) RETURNING created_at`,
			c.ID, p.TenantID, c.Type, cfg, c.SecretCiphertext, keyID).Scan(&c.CreatedAt); err != nil {
			return err
		}
		return r.record(ctx, tx, p, "notification_channel.created", "Notification channel created", c.ID, nil,
			channelCreatedAudit{ID: c.ID, Type: c.Type, Verified: false, Disabled: false, CreatedAt: c.CreatedAt.UTC().Format(time.RFC3339Nano)})
	})
}

// Load is Tx V1: read one channel visible in the principal's tenant.
func (r *repository) Load(ctx context.Context, p *authmiddleware.Principal, id string) (*channel, error) {
	var c *channel
	err := withTenantTx(ctx, r.pool, r.timeout, p.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		c, err = scanChannel(tx.QueryRow(ctx, `SELECT `+channelColumns+` FROM notification_channels WHERE id = $1::uuid`, id))
		return err
	})
	return c, err
}

// MarkVerified is Tx V2: set verified (only if still unverified and
// enabled) and record the audit event in the same transaction. changed is
// false when another request verified or disabled it first.
func (r *repository) MarkVerified(ctx context.Context, p *authmiddleware.Principal, id string) (c *channel, changed bool, err error) {
	err = withTenantTx(ctx, r.pool, r.timeout, p.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		var at time.Time
		e := tx.QueryRow(ctx, `UPDATE notification_channels SET verified = true, verified_at = now()
			WHERE id = $1::uuid AND verified = false AND disabled_at IS NULL RETURNING verified_at`, id).Scan(&at)
		switch {
		case errors.Is(e, pgx.ErrNoRows):
		case e != nil:
			return e
		default:
			changed = true
			if err := r.record(ctx, tx, p, "notification_channel.verified", "Notification channel verified", id,
				channelVerifiedAudit{Verified: false, VerifiedAt: nil}, channelVerifiedAudit{Verified: true, VerifiedAt: rfc3339(at)}); err != nil {
				return err
			}
		}
		var err error
		c, err = scanChannel(tx.QueryRow(ctx, `SELECT `+channelColumns+` FROM notification_channels WHERE id = $1::uuid`, id))
		return err
	})
	return c, changed, err
}

// StartEmailCode is Tx E1: enforce the 60 s resend limit and store the
// keyed hash of a new code (expiry now + 15 min, attempts reset). The code
// itself is sent by the caller after COMMIT.
func (r *repository) StartEmailCode(ctx context.Context, p *authmiddleware.Principal, id string, hash func(c *channel) []byte) (*channel, error) {
	var out *channel
	err := withTenantTx(ctx, r.pool, r.timeout, p.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		c, err := scanChannel(tx.QueryRow(ctx, `SELECT `+channelColumns+` FROM notification_channels WHERE id = $1::uuid FOR NO KEY UPDATE`, id))
		if err != nil {
			return err
		}
		out = c
		if c.DisabledAt != nil {
			return errChannelDisabled
		}
		if c.Verified {
			return nil
		}
		var tooSoon bool
		if err := tx.QueryRow(ctx, `SELECT coalesce(last_code_sent_at > now() - $2::interval, false) FROM notification_channels WHERE id = $1::uuid`,
			id, fmt.Sprintf("%d seconds", int(codeResendAfter/time.Second))).Scan(&tooSoon); err != nil {
			return err
		}
		if tooSoon {
			return errResendTooSoon
		}
		_, err = tx.Exec(ctx, `UPDATE notification_channels SET verification_code_hash = $2, verification_expires_at = now() + $3::interval,
			verification_attempts = 0, last_code_sent_at = now() WHERE id = $1::uuid`,
			id, hash(c), fmt.Sprintf("%d seconds", int(codeTTL/time.Second)))
		return err
	})
	return out, err
}

// ConfirmEmailCode is Tx E2: lock the row, check expiry and attempts,
// compare in constant time (check); on a match set verified, clear the
// code and record the audit event; on a mismatch count the attempt (and
// invalidate the code at the limit). The attempt count is committed even
// when the code is wrong.
func (r *repository) ConfirmEmailCode(ctx context.Context, p *authmiddleware.Principal, id string, check func(c *channel) bool) (*channel, error) {
	var out *channel
	var outcome error
	err := withTenantTx(ctx, r.pool, r.timeout, p.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		c, err := scanChannel(tx.QueryRow(ctx, `SELECT `+channelColumns+` FROM notification_channels WHERE id = $1::uuid FOR NO KEY UPDATE`, id))
		if err != nil {
			return err
		}
		out = c
		switch {
		case c.DisabledAt != nil:
			outcome = errChannelDisabled
			return nil
		case c.Verified:
			return nil
		case c.CodeHash == nil && c.CodeAttempts >= codeMaxAttempts:
			outcome = errCodeExhausted
			return nil
		case c.CodeHash == nil:
			outcome = errNoPendingCode
			return nil
		}
		var expired bool
		if err := tx.QueryRow(ctx, `SELECT verification_expires_at <= now() FROM notification_channels WHERE id = $1::uuid`, id).Scan(&expired); err != nil {
			return err
		}
		if expired {
			outcome = errCodeExpired
			_, err := tx.Exec(ctx, `UPDATE notification_channels SET verification_code_hash = NULL, verification_expires_at = NULL WHERE id = $1::uuid`, id)
			return err
		}
		if !check(c) {
			// Wrong attempts 1..5 answer invalid_code; the 5th also
			// invalidates the code, so any further attempt (more than 5
			// failed attempts) answers code_exhausted.
			attempts := c.CodeAttempts + 1
			if attempts >= codeMaxAttempts {
				outcome = errInvalidCode
				_, err := tx.Exec(ctx, `UPDATE notification_channels SET verification_attempts = $2, verification_code_hash = NULL,
					verification_expires_at = NULL WHERE id = $1::uuid`, id, attempts)
				return err
			}
			outcome = errInvalidCode
			_, err := tx.Exec(ctx, `UPDATE notification_channels SET verification_attempts = $2 WHERE id = $1::uuid`, id, attempts)
			return err
		}
		var at time.Time
		if err := tx.QueryRow(ctx, `UPDATE notification_channels SET verified = true, verified_at = now(), verification_code_hash = NULL,
			verification_expires_at = NULL, verification_attempts = 0 WHERE id = $1::uuid RETURNING verified_at`, id).Scan(&at); err != nil {
			return err
		}
		if err := r.record(ctx, tx, p, "notification_channel.verified", "Notification channel verified", id,
			channelVerifiedAudit{Verified: false, VerifiedAt: nil}, channelVerifiedAudit{Verified: true, VerifiedAt: rfc3339(at)}); err != nil {
			return err
		}
		out, err = scanChannel(tx.QueryRow(ctx, `SELECT `+channelColumns+` FROM notification_channels WHERE id = $1::uuid`, id))
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, outcome
}

// Disable is Tx D: the first call sets disabled_at, ends the channel's
// pending dispatches as failed_permanent (channel_disabled) and records the
// audit event; a repeated call changes nothing and is not audited.
func (r *repository) Disable(ctx context.Context, p *authmiddleware.Principal, id string) (changed bool, err error) {
	err = withTenantTx(ctx, r.pool, r.timeout, p.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM notification_channels WHERE id = $1::uuid)`, id).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return errChannelNotFound
		}
		var at time.Time
		e := tx.QueryRow(ctx, `UPDATE notification_channels SET disabled_at = now() WHERE id = $1::uuid AND disabled_at IS NULL RETURNING disabled_at`, id).Scan(&at)
		if errors.Is(e, pgx.ErrNoRows) {
			return nil
		}
		if e != nil {
			return e
		}
		changed = true
		if _, err := tx.Exec(ctx, `UPDATE notification_dispatches SET status = 'failed_permanent', last_result_code = 'channel_disabled',
			next_attempt_at = NULL WHERE notification_channel_id = $1::uuid AND status = 'pending'`, id); err != nil {
			return err
		}
		return r.record(ctx, tx, p, "notification_channel.disabled", "Notification channel disabled", id,
			channelDisabledAudit{DisabledAt: nil}, channelDisabledAudit{DisabledAt: rfc3339(at)})
	})
	return changed, err
}
