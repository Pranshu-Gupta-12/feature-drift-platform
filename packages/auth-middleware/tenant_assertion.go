package authmiddleware

// Tenant assertions (Task 25, ADR-0015; ADR-0005 candidate A).
//
// The API Gateway signs, for every allowed /v1 request, one short-lived
// assertion per database login of the routed service and sends them in
// the X-Fddp-Tenant-Assertion header. The database verifies an assertion
// in fddp_auth.begin_tenant (migrations 0026 and timeseries/0005), counts
// its uses (at most 4) and binds its tenant to the transaction; restrictive
// row-level security policies then admit only that tenant for the logins
// that are cut over. A holder of such a login's password alone cannot
// choose a tenant any more (threat T2).
//
// This file holds the one format both sides use, the request-context
// plumbing, and BeginTx, which the request-path services use to open a
// tenant transaction:
//
//	v1.<kid>.<payload>.<mac>
//	payload = base64url(JSON {"tid","sub","aud","iat","exp","jti"}), no padding
//	mac     = base64url(HMAC-SHA256(key[kid], "v1.<kid>.<payload>")), no padding
//
// The format has no algorithm field, so a verifier cannot be talked into
// another algorithm. No assertion is ever logged.

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TenantAssertionHeader carries the gateway's assertions to a service:
// comma-separated, one per database login of that service. Clients cannot
// send it: the gateway refuses every x-fddp-* request header (Task 23).
const TenantAssertionHeader = "X-Fddp-Tenant-Assertion"

const (
	// DefaultAssertionTTL is an assertion's lifetime (owner decision A4).
	DefaultAssertionTTL = 60 * time.Second
	// MaxAssertionLifetime is the longest exp - iat the database accepts.
	MaxAssertionLifetime = 120 * time.Second
	// MinAssertionKeyBytes is the shortest accepted HMAC key.
	MinAssertionKeyBytes = 32

	assertionVersion = "v1"
)

var assertionKeyID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)

// ErrTenantAssertion is returned when a request carries assertions but
// none is usable for this login and tenant. It never says why.
var ErrTenantAssertion = errors.New("authmiddleware: no usable tenant assertion")

// AssertionKey is one HMAC key with its key ID.
type AssertionKey struct {
	ID     string
	Secret []byte
}

// ParseAssertionKeys reads "kid:base64key[,kid:base64key...]" (standard
// base64, at least 32 bytes each). The first entry is the signing key; the
// others are listed for rotation. Errors never include key material.
func ParseAssertionKeys(spec string) ([]AssertionKey, error) {
	var keys []AssertionKey
	seen := map[string]bool{}
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		kid, b64, ok := strings.Cut(part, ":")
		if !ok || !assertionKeyID.MatchString(kid) {
			return nil, fmt.Errorf("assertion keys: each entry is kid:base64key with a kid of 1-32 [A-Za-z0-9_-]")
		}
		if seen[kid] {
			return nil, fmt.Errorf("assertion keys: key id %q listed twice", kid)
		}
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil || len(raw) < MinAssertionKeyBytes {
			return nil, fmt.Errorf("assertion keys: key %q must be at least %d bytes, base64", kid, MinAssertionKeyBytes)
		}
		seen[kid] = true
		keys = append(keys, AssertionKey{ID: kid, Secret: raw})
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("assertion keys: at least one key is required")
	}
	return keys, nil
}

// AssertionClaims is the payload. Field order is the JSON order.
type AssertionClaims struct {
	Tenant   string `json:"tid"`
	Subject  string `json:"sub"`
	Audience string `json:"aud"` // the one database login allowed to use it
	IssuedAt int64  `json:"iat"` // Unix seconds
	Expires  int64  `json:"exp"` // Unix seconds
	ID       string `json:"jti"` // 128 random bits, base64url
}

// NewAssertionClaims fills iat, exp and a fresh 128-bit jti.
func NewAssertionClaims(tenant, subject, audience string, now time.Time, ttl time.Duration) (AssertionClaims, error) {
	if ttl <= 0 || ttl > MaxAssertionLifetime {
		return AssertionClaims{}, fmt.Errorf("assertion lifetime must be in (0, %s]", MaxAssertionLifetime)
	}
	var jti [16]byte
	if _, err := rand.Read(jti[:]); err != nil {
		return AssertionClaims{}, err
	}
	return AssertionClaims{
		Tenant: strings.ToLower(tenant), Subject: subject, Audience: audience,
		IssuedAt: now.Unix(), Expires: now.Add(ttl).Unix(),
		ID: base64.RawURLEncoding.EncodeToString(jti[:]),
	}, nil
}

// SignTenantAssertion returns "v1.<kid>.<payload>.<mac>".
func SignTenantAssertion(key AssertionKey, c AssertionClaims) (string, error) {
	if !assertionKeyID.MatchString(key.ID) || len(key.Secret) < MinAssertionKeyBytes {
		return "", fmt.Errorf("assertion key: invalid")
	}
	if c.Tenant == "" || c.Audience == "" || c.ID == "" || c.Expires <= c.IssuedAt {
		return "", fmt.Errorf("assertion claims: incomplete")
	}
	body, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	signed := assertionVersion + "." + key.ID + "." + base64.RawURLEncoding.EncodeToString(body)
	m := hmac.New(sha256.New, key.Secret)
	m.Write([]byte(signed))
	return signed + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil)), nil
}

// peekAssertion decodes the payload WITHOUT checking the MAC: services use
// it only to pick the assertion meant for their login and to compare its
// tenant with the principal's. The database is the verifier.
func peekAssertion(token string) (AssertionClaims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 4 || parts[0] != assertionVersion {
		return AssertionClaims{}, ErrTenantAssertion
	}
	body, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return AssertionClaims{}, ErrTenantAssertion
	}
	var c AssertionClaims
	if err := json.Unmarshal(body, &c); err != nil {
		return AssertionClaims{}, ErrTenantAssertion
	}
	return c, nil
}

// assertionHeader is the X-Fddp-Tenant-Assertion header of the request:
// present (possibly with no usable token) or absent.
type assertionHeader struct{ tokens []string }

type assertionContextKey struct{}

// WithTenantAssertions stores the header's values in ctx. Middleware calls
// it for every request that carries the header.
func WithTenantAssertions(ctx context.Context, headerValues []string) context.Context {
	var h assertionHeader
	for _, v := range headerValues {
		for _, t := range strings.Split(v, ",") {
			if t = strings.TrimSpace(t); t != "" {
				h.tokens = append(h.tokens, t)
			}
		}
	}
	return context.WithValue(ctx, assertionContextKey{}, h)
}

// assertionFor returns the assertion for this login and tenant, "" when
// the request carried no assertion header (the old app.tenant_id path,
// owner decision A3: a cut-over login then sees no rows), or
// ErrTenantAssertion when the header is present but has none for this
// login, or one for another tenant. minted reports a test-minted one.
func assertionFor(ctx context.Context, login, tenantID string) (assertion string, minted bool, err error) {
	h, present := ctx.Value(assertionContextKey{}).(assertionHeader)
	if !present {
		if m := testMinter.Load(); m != nil {
			a, err := m.mint(login, tenantID)
			return a, true, err
		}
		return "", false, nil
	}
	for _, tok := range h.tokens {
		c, err := peekAssertion(tok)
		if err != nil || c.Audience != login {
			continue
		}
		if !strings.EqualFold(c.Tenant, tenantID) {
			return "", false, ErrTenantAssertion
		}
		return tok, false, nil
	}
	return "", false, ErrTenantAssertion
}

// BeginTx opens a tenant transaction on pool. When the request carries an
// assertion for the pool's login, it is verified and bound in the database
// first (fddp_auth.begin_tenant); a read-only transaction then becomes
// read-only only after that call, because counting the assertion's use is
// a write. Without an assertion header it is pool.BeginTx(ctx, opts)
// unchanged. The caller still sets app.tenant_id as before.
func BeginTx(ctx context.Context, pool *pgxpool.Pool, tenantID string, opts pgx.TxOptions) (pgx.Tx, error) {
	assertion, minted, err := assertionFor(ctx, pool.Config().ConnConfig.User, tenantID)
	if err != nil {
		return nil, err
	}
	if assertion == "" {
		return pool.BeginTx(ctx, opts)
	}
	readOnly := opts.AccessMode == pgx.ReadOnly
	opts.AccessMode = ""
	tx, err := pool.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	use := true
	if minted {
		// Tests only: a database without the verifier (before 0026 /
		// timeseries 0005), or a login that is not cut over and so may not
		// call it (fddp_app, r27), keeps the old path. Read from the
		// catalog: naming a schema the login may not use would raise. A
		// gateway assertion is never skipped.
		if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT pg_catalog.has_schema_privilege(n.oid, 'USAGE')
				AND pg_catalog.has_function_privilege(p.oid, 'EXECUTE')
			FROM pg_catalog.pg_proc p JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace
			WHERE n.nspname = 'fddp_auth' AND p.proname = 'begin_tenant'), false)`).Scan(&use); err != nil {
			_ = tx.Rollback(context.WithoutCancel(ctx))
			return nil, err
		}
	}
	if use {
		if _, err := tx.Exec(ctx, "SELECT fddp_auth.begin_tenant($1)", assertion); err != nil {
			_ = tx.Rollback(context.WithoutCancel(ctx))
			return nil, fmt.Errorf("authmiddleware: tenant assertion refused: %w", err)
		}
	}
	if readOnly {
		if _, err := tx.Exec(ctx, "SET TRANSACTION READ ONLY"); err != nil {
			_ = tx.Rollback(context.WithoutCancel(ctx))
			return nil, err
		}
	}
	return tx, nil
}

// testMinter, when set, signs an assertion for every tenant transaction of
// a request that carried no assertion header. Only tests set it
// (EnableTestAssertionMinting): a service that held the key could mint for
// any tenant, which is exactly what ADR-0005 rules out.
var testMinter atomic.Pointer[assertionMinter]

type assertionMinter struct{ key AssertionKey }

func (m *assertionMinter) mint(login, tenantID string) (string, error) {
	c, err := NewAssertionClaims(tenantID, "test", login, time.Now(), DefaultAssertionTTL)
	if err != nil {
		return "", err
	}
	return SignTenantAssertion(m.key, c)
}

// EnableTestAssertionMinting is for tests only, never for service code: it
// makes BeginTx mint an assertion with the first key of spec (the format
// of ParseAssertionKeys) whenever a request carried none, so a service's
// integration tests can run as its cut-over login. An empty spec turns it
// off.
func EnableTestAssertionMinting(spec string) error {
	if spec == "" {
		testMinter.Store(nil)
		return nil
	}
	keys, err := ParseAssertionKeys(spec)
	if err != nil {
		return err
	}
	testMinter.Store(&assertionMinter{key: keys[0]})
	return nil
}
