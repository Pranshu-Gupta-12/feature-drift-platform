package main

// Tenant assertions (Task 25, ADR-0015; ADR-0005 candidate A, issuer side).
//
// For every allowed /v1 request the auth service signs one assertion per
// database login of the routed service (owner decision A4: per login and
// request, at most 4 uses in the database, 60 s) and returns them to Envoy
// in X-Fddp-Tenant-Assertion, which Envoy copies to the upstream request
// (allowed_upstream_headers). The format and the signer are
// packages/auth-middleware's (tenant_assertion.go). The key is HMAC-SHA256
// (owner decision A1); it lives only here and, for verification, in each
// database's fddp_auth.keys. No assertion is ever logged.

import (
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// defaultAssertionLogins are the database logins each service uses
// (migration 0024; the query service also reads TimescaleDB as
// fddp_metrics_reader). ASSERTION_LOGINS replaces the whole map.
var defaultAssertionLogins = map[string][]string{
	"model-registry-service": {"fddp_registry"},
	"ingestion-service":      {"fddp_ingestion"},
	"baseline-service":       {"fddp_baseline"},
	"query-service":          {"fddp_query", "fddp_metrics_reader"},
	"alert-rule-service":     {"fddp_alert_rules"},
	"notification-service":   {"fddp_notification"},
	"rbac-service":           {"fddp_rbac"},         // Task 34 (migration 0034)
	"audit-service":          {"fddp_audit_reader"}, // Task 36 (migration 0036)
	"billing-service":        {"fddp_usage"},        // Task 37 (migration 0037)
}

var loginName = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

// assertionConfig is off unless ASSERTION_KEYS is set.
type assertionConfig struct {
	Keys   string              // ASSERTION_KEYS: kid:base64(>=32 bytes)[,...], the first one signs
	TTL    time.Duration       // ASSERTION_TTL, default 60s, at most 120s
	Logins map[string][]string // ASSERTION_LOGINS: service=login[+login][;...]
}

func (a assertionConfig) enabled() bool { return a.Keys != "" }

func assertionFromEnv() (assertionConfig, error) {
	a := assertionConfig{Keys: os.Getenv("ASSERTION_KEYS"), Logins: defaultAssertionLogins}
	if !a.enabled() {
		return a, nil
	}
	ttl, err := time.ParseDuration(envOr("ASSERTION_TTL", authmiddleware.DefaultAssertionTTL.String()))
	if err != nil || ttl <= 0 || ttl > authmiddleware.MaxAssertionLifetime {
		return a, fmt.Errorf("ASSERTION_TTL must be a duration in (0, %s]", authmiddleware.MaxAssertionLifetime)
	}
	a.TTL = ttl
	if spec := os.Getenv("ASSERTION_LOGINS"); spec != "" {
		if a.Logins, err = parseAssertionLogins(spec); err != nil {
			return a, err
		}
	}
	return a, nil
}

// parseAssertionLogins reads "service=login[+login][;service=...]". Every
// service must be one the route table routes to.
func parseAssertionLogins(spec string) (map[string][]string, error) {
	known := map[string]bool{}
	for _, op := range builtOperations {
		known[op.Service] = true
	}
	out := map[string][]string{}
	for _, part := range strings.Split(spec, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		svc, list, ok := strings.Cut(part, "=")
		if !ok || !known[svc] {
			return nil, fmt.Errorf("ASSERTION_LOGINS: %q is not service=login[+login] for a routed service", part)
		}
		if _, dup := out[svc]; dup {
			return nil, fmt.Errorf("ASSERTION_LOGINS: service %q listed twice", svc)
		}
		for _, l := range strings.Split(list, "+") {
			if !loginName.MatchString(l) {
				return nil, fmt.Errorf("ASSERTION_LOGINS: %q is not a database login name", l)
			}
			out[svc] = append(out[svc], l)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("ASSERTION_LOGINS: no entries")
	}
	return out, nil
}

// assertionSigner signs a request's assertions.
type assertionSigner struct {
	key    authmiddleware.AssertionKey
	ttl    time.Duration
	logins map[string][]string
	now    func() time.Time
}

func newAssertionSigner(a assertionConfig) (*assertionSigner, error) {
	keys, err := authmiddleware.ParseAssertionKeys(a.Keys)
	if err != nil {
		return nil, fmt.Errorf("ASSERTION_KEYS: %w", err)
	}
	return &assertionSigner{key: keys[0], ttl: a.TTL, logins: a.Logins, now: time.Now}, nil
}

// header returns the X-Fddp-Tenant-Assertion value for a request to
// service by p: one assertion per login, comma-separated. A service with no
// listed login gets "" (no header).
func (s *assertionSigner) header(service string, p *authmiddleware.Principal) (string, error) {
	logins := s.logins[service]
	out := make([]string, 0, len(logins))
	now := s.now()
	for _, l := range logins {
		c, err := authmiddleware.NewAssertionClaims(p.TenantID, p.Subject, l, now, s.ttl)
		if err != nil {
			return "", err
		}
		a, err := authmiddleware.SignTenantAssertion(s.key, c)
		if err != nil {
			return "", err
		}
		out = append(out, a)
	}
	return strings.Join(out, ","), nil
}

// describe lists the configuration for the startup log: key ID and logins,
// never key material.
func (s *assertionSigner) describe() string {
	svcs := make([]string, 0, len(s.logins))
	for svc, l := range s.logins {
		svcs = append(svcs, svc+"="+strings.Join(l, "+"))
	}
	sort.Strings(svcs)
	return fmt.Sprintf("key %s, lifetime %s, logins %s", s.key.ID, s.ttl, strings.Join(svcs, ";"))
}
