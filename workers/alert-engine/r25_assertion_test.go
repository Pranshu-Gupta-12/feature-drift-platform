package main

// Task 25 (ADR-0015, migration 0026): the Alert Rule Service's login,
// fddp_alert_rules, is cut over to tenant assertions; a self-set
// app.tenant_id no longer opens any row for it. The tests that run Task 18's
// statements as that login (AE-39, AE-61) therefore present an assertion,
// minted here with the acceptance harness's key (TEST_ASSERTION_KEY) in the
// format of packages/auth-middleware (v1.<kid>.<payload>.<mac>,
// HMAC-SHA256), as the gateway would sign it. This worker module does not
// depend on auth-middleware, so the few lines of signing are repeated here.
// Without the key the statements run as before.

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type testAssertionKey struct {
	kid    string
	secret []byte
}

var errBadAssertionKey = errors.New("TEST_ASSERTION_KEY is not kid:base64(at least 32 bytes)")

// assertionKey returns the first key of TEST_ASSERTION_KEY, or ok=false.
func assertionKey() (testAssertionKey, bool, error) {
	spec := strings.TrimSpace(strings.Split(os.Getenv("TEST_ASSERTION_KEY"), ",")[0])
	if spec == "" {
		return testAssertionKey{}, false, nil
	}
	kid, b64, ok := strings.Cut(spec, ":")
	secret, err := base64.StdEncoding.DecodeString(b64)
	if !ok || err != nil || len(secret) < 32 {
		return testAssertionKey{}, false, errBadAssertionKey
	}
	return testAssertionKey{kid: kid, secret: secret}, true, nil
}

func mintAssertion(k testAssertionKey, tenant, login string) (string, error) {
	var jti [16]byte
	if _, err := rand.Read(jti[:]); err != nil {
		return "", err
	}
	now := time.Now().Unix()
	body, err := json.Marshal(struct {
		Tenant   string `json:"tid"`
		Subject  string `json:"sub"`
		Audience string `json:"aud"`
		IssuedAt int64  `json:"iat"`
		Expires  int64  `json:"exp"`
		ID       string `json:"jti"`
	}{strings.ToLower(tenant), "alert-engine-test", login, now, now + 60, base64.RawURLEncoding.EncodeToString(jti[:])})
	if err != nil {
		return "", err
	}
	signed := "v1." + k.kid + "." + base64.RawURLEncoding.EncodeToString(body)
	m := hmac.New(sha256.New, k.secret)
	m.Write([]byte(signed))
	return signed + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil)), nil
}

// verifiedExec runs sql in one transaction of p as tenant: with the key, the
// key is (re)loaded into p's database through owner (the operator's step;
// idempotent) and the transaction first presents an assertion for p's login;
// without it, as tenantExec. It never calls t, so goroutines may use it.
func verifiedExec(ctx context.Context, owner, p *pgxpool.Pool, tenant, sql string, args ...any) error {
	k, ok, err := assertionKey()
	if err != nil {
		return err
	}
	if !ok {
		return tenantExec(ctx, p, tenant, sql, args...)
	}
	if _, err := owner.Exec(ctx, `SELECT fddp_auth.put_key($1, $2, now() - interval '1 hour', NULL)`, k.kid, k.secret); err != nil {
		return err
	}
	a, err := mintAssertion(k, tenant, p.Config().ConnConfig.User)
	if err != nil {
		return err
	}
	tx, err := p.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT fddp_auth.begin_tenant($1)`, a); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "SET LOCAL app.tenant_id = '"+tenant+"'"); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, sql, args...); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
