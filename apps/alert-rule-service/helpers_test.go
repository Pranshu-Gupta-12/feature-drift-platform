package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/feature-drift-platform/packages/audit"
	"github.com/feature-drift-platform/packages/audit/audittest"
	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
	rbacpolicy "github.com/feature-drift-platform/packages/rbac-policy"
)

const (
	tenantA  = "11111111-1111-4111-8111-111111111111"
	tenantB  = "22222222-2222-4222-8222-222222222222"
	modelA   = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	versionA = "a1a1a1a1-a1a1-4a1a-8a1a-a1a1a1a1a1a1"
	modelB   = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	versionB = "b1b1b1b1-b1b1-4b1b-8b1b-b1b1b1b1b1b1"

	featureSchemaA = `{"age":"number","country":"string","is_member":"boolean","embedding":"number-array","weird":"date"}`
)

func newUUID(t *testing.T) string {
	t.Helper()
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// ---- fake repository (with call counter) ----

type fakeVersion struct{ tenant, model, schema, spec string } // spec: performance_spec (Task 29), "" = none

type fakeRule struct {
	tenant     string
	rule       AlertRule
	referenced bool
}

// fakeRepo is an in-memory Repository. It applies the same parent-chain
// and schema rules as pgxRepository (checkFeature, thresholdInDomain) and
// calls its audit.Writer for every successful mutation, so handler tests
// can count repository and audit calls.
type fakeRepo struct {
	mu       sync.Mutex
	versions map[string]fakeVersion
	rules    map[string]*fakeRule
	audit    audit.Writer
	calls    atomic.Int64
	err      error        // when set, every call fails with it
	alerts   []*fakeAlert // Task 33
}

func newFakeRepo(w audit.Writer) *fakeRepo {
	return &fakeRepo{
		versions: map[string]fakeVersion{
			versionA: {tenantA, modelA, featureSchemaA, performanceSpecA},
			versionB: {tenantB, modelB, featureSchemaA, ""},
		},
		rules: map[string]*fakeRule{},
		audit: w,
	}
}

func (f *fakeRepo) record(ctx context.Context, p *authmiddleware.Principal, action, id string, before, after any) error {
	e := audit.Event{Action: action, ResourceType: "alert_rule", ResourceID: id, Summary: action}
	if before != nil {
		e.Before, _ = json.Marshal(before)
	}
	if after != nil {
		e.After, _ = json.Marshal(after)
	}
	_, err := f.audit.Record(ctx, nil, audit.Principal{TenantID: p.TenantID, Subject: p.Subject, AuthMethod: p.AuthMethod}, e)
	return err
}

func (f *fakeRepo) CreateRule(ctx context.Context, p *authmiddleware.Principal, modelID, versionID string, in NewRule) (*AlertRule, error) {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	v, ok := f.versions[strings.ToLower(versionID)]
	if !ok || v.tenant != p.TenantID || v.model != strings.ToLower(modelID) {
		return nil, ErrVersionNotFound
	}
	if fe := checkRuleTarget([]byte(v.schema), []byte(v.spec), in.FeatureName, in.MetricType); fe != nil {
		return nil, &SchemaValidationError{Field: *fe}
	}
	r := AlertRule{ID: newUUIDNoT(), ModelVersionID: strings.ToLower(versionID), FeatureName: in.FeatureName, MetricType: in.MetricType,
		Threshold: in.Threshold, Comparison: in.Comparison, SuppressionWindow: in.SuppressionWindow,
		CriticalThreshold: in.CriticalThreshold, CriticalAfter: in.CriticalAfter, Enabled: in.Enabled}
	if err := f.record(ctx, p, "alert_rule.created", r.ID, nil, newAlertRuleAudit(&r)); err != nil {
		return nil, err
	}
	f.rules[r.ID] = &fakeRule{tenant: p.TenantID, rule: r}
	return &r, nil
}

func (f *fakeRepo) ListRules(_ context.Context, tenantID, modelID, versionID string, limit, offset int64) ([]AlertRule, error) {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	v, ok := f.versions[strings.ToLower(versionID)]
	if !ok || v.tenant != tenantID || v.model != strings.ToLower(modelID) {
		return nil, ErrVersionNotFound
	}
	out := make([]AlertRule, 0)
	for _, r := range f.rules {
		if r.tenant == tenantID && r.rule.ModelVersionID == strings.ToLower(versionID) {
			out = append(out, r.rule)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.FeatureName != b.FeatureName {
			return a.FeatureName < b.FeatureName
		}
		if a.MetricType != b.MetricType {
			return a.MetricType < b.MetricType
		}
		return a.ID < b.ID
	})
	if offset >= int64(len(out)) {
		return []AlertRule{}, nil
	}
	end := offset + limit
	if end > int64(len(out)) {
		end = int64(len(out))
	}
	return out[offset:end], nil
}

func (f *fakeRepo) find(tenant, modelID, versionID, ruleID string) (*fakeRule, bool) {
	r, ok := f.rules[strings.ToLower(ruleID)]
	if !ok || r.tenant != tenant || r.rule.ModelVersionID != strings.ToLower(versionID) {
		return nil, false
	}
	if v := f.versions[r.rule.ModelVersionID]; v.model != strings.ToLower(modelID) {
		return nil, false
	}
	return r, true
}

func (f *fakeRepo) UpdateRule(ctx context.Context, p *authmiddleware.Principal, modelID, versionID, ruleID string, patch RulePatch) (*AlertRule, error) {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	r, ok := f.find(p.TenantID, modelID, versionID, ruleID)
	if !ok {
		return nil, ErrRuleNotFound
	}
	if patch.Threshold != nil && !thresholdInDomain(r.rule.MetricType, *patch.Threshold) {
		return nil, &SchemaValidationError{Field: fieldError{Field: "threshold", Message: msgThresholdDomain}}
	}
	if patch.SuppressionSet && !suppressionFits(r.rule.MetricType, patch.SuppressionWindow) {
		msg := msgSuppression
		if conceptMetric(r.rule.MetricType) {
			msg = msgConceptSuppression
		}
		return nil, &SchemaValidationError{Field: fieldError{Field: "suppression_window", Message: msg}}
	}
	if fe := patch.checkCritical(&r.rule); fe != nil {
		return nil, &SchemaValidationError{Field: *fe}
	}
	next := r.rule
	if patch.CriticalThresholdSet {
		next.CriticalThreshold = patch.CriticalThreshold
	}
	if patch.CriticalAfterSet {
		next.CriticalAfter = patch.CriticalAfter
	}
	if patch.Threshold != nil {
		next.Threshold = *patch.Threshold
	}
	if patch.Comparison != nil {
		next.Comparison = *patch.Comparison
	}
	if patch.SuppressionSet {
		next.SuppressionWindow = patch.SuppressionWindow
	}
	if patch.Enabled != nil {
		next.Enabled = *patch.Enabled
	}
	// The production serializers, so these tests exercise them.
	before, _ := changeOf(patch, &r.rule)
	after, _ := changeOf(patch, &next)
	if err := f.record(ctx, p, "alert_rule.updated", r.rule.ID, before, after); err != nil {
		return nil, err
	}
	r.rule = next
	return &next, nil
}

func (f *fakeRepo) DeleteRule(ctx context.Context, p *authmiddleware.Principal, modelID, versionID, ruleID string) error {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	r, ok := f.find(p.TenantID, modelID, versionID, ruleID)
	if !ok {
		return ErrRuleNotFound
	}
	if r.referenced {
		return ErrReferenced
	}
	if err := f.record(ctx, p, "alert_rule.deleted", r.rule.ID, newAlertRuleAudit(&r.rule), nil); err != nil {
		return err
	}
	delete(f.rules, r.rule.ID)
	return nil
}

var idCounter atomic.Int64

func newUUIDNoT() string {
	n := idCounter.Add(1)
	return fmt.Sprintf("cccccccc-cccc-4ccc-8ccc-%012d", n)
}

// ---- simulated OIDC issuer (same construction as apps/baseline-service) ----

const (
	testClientID = "alert-rule-service-test"
	testKID      = "test-key-1"
)

type oidcIssuer struct {
	srv *httptest.Server
	key *rsa.PrivateKey
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

var (
	issuerOnce sync.Once
	sharedKey  *rsa.PrivateKey
	otherKey   *rsa.PrivateKey
)

func keys(t *testing.T) (*rsa.PrivateKey, *rsa.PrivateKey) {
	issuerOnce.Do(func() {
		var err error
		if sharedKey, err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
			panic(err)
		}
		if otherKey, err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
			panic(err)
		}
	})
	return sharedKey, otherKey
}

func newOIDCIssuer(t *testing.T) *oidcIssuer {
	t.Helper()
	key, _ := keys(t)
	iss := &oidcIssuer{key: key}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		u := iss.srv.URL
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"issuer": u, "authorization_endpoint": u + "/auth", "token_endpoint": u + "/token", "jwks_uri": u + "/jwks",
			"response_types_supported": []string{"id_token"}, "subject_types_supported": []string{"public"},
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"keys": []map[string]interface{}{{
			"kty": "RSA", "kid": testKID, "use": "sig", "alg": "RS256",
			"n": b64(key.PublicKey.N.Bytes()), "e": b64(big.NewInt(int64(key.PublicKey.E)).Bytes()),
		}}})
	})
	iss.srv = httptest.NewServer(mux)
	t.Cleanup(iss.srv.Close)
	return iss
}

func (i *oidcIssuer) sign(t *testing.T, key *rsa.PrivateKey, claims map[string]interface{}) string {
	t.Helper()
	h, _ := json.Marshal(map[string]interface{}{"alg": "RS256", "typ": "JWT", "kid": testKID})
	c, _ := json.Marshal(claims)
	in := b64(h) + "." + b64(c)
	sum := sha256.Sum256([]byte(in))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return in + "." + b64(sig)
}

func (i *oidcIssuer) claims(tenant, role string) map[string]interface{} {
	now := time.Now()
	c := map[string]interface{}{"iss": i.srv.URL, "sub": "user-" + role, "aud": testClientID,
		"exp": now.Add(time.Hour).Unix(), "iat": now.Unix(), "tenant_id": tenant}
	if role != "" {
		c["role"] = role
	}
	return c
}

func (i *oidcIssuer) token(t *testing.T, tenant, role string) string {
	return i.sign(t, i.key, i.claims(tenant, role))
}

func newAuthenticator(t *testing.T, iss *oidcIssuer) authmiddleware.Authenticator {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	auth, err := authmiddleware.NewOIDCAuthenticator(ctx, authmiddleware.OIDCConfig{
		IssuerURL: iss.srv.URL, ClientID: testClientID, TenantClaim: "tenant_id", RoleClaim: "role", ScopeClaim: "scope",
	})
	if err != nil {
		t.Fatal(err)
	}
	return auth
}

// ---- API test harness: real OIDC middleware + real RBAC + fake repo ----

type apiEnv struct {
	iss   *oidcIssuer
	repo  *fakeRepo
	audit *audittest.FakeRecorder
	srv   http.Handler
	logs  *logBuf
}

func newAPI(t *testing.T) *apiEnv {
	t.Helper()
	iss := newOIDCIssuer(t)
	rec := &audittest.FakeRecorder{}
	repo := newFakeRepo(rec)
	h := newHandlers(repo, rbacpolicy.MustLoad())
	logs := &logBuf{}
	h.logf = logs.logf
	return &apiEnv{iss: iss, repo: repo, audit: rec, srv: newServer(h, newAuthenticator(t, iss)), logs: logs}
}

type response struct {
	code   int
	body   string
	header http.Header
}

// do sends a request; body is sent verbatim when it is a string or
// []byte, JSON-encoded otherwise.
func (e *apiEnv) do(t *testing.T, method, path, token string, body interface{}, hdr ...string) response {
	t.Helper()
	return doRequest(t, e.srv, method, path, token, body, hdr...)
}

func doRequest(t *testing.T, srv http.Handler, method, path, token string, body interface{}, hdr ...string) response {
	t.Helper()
	var r io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		r = strings.NewReader(b)
	case []byte:
		r = bytes.NewReader(b)
	default:
		raw, _ := json.Marshal(b)
		r = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, r)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return response{code: rec.Code, body: rec.Body.String(), header: rec.Header()}
}

func rulesPath(model, version string) string {
	return "/v1/models/" + model + "/versions/" + version + "/alert-rules"
}

func rulePath(model, version, rule string) string {
	return rulesPath(model, version) + "/" + rule
}

func validCreate() map[string]interface{} {
	return map[string]interface{}{"feature_name": "age", "metric_type": "psi", "threshold": 0.2, "comparison": "gt"}
}

func with(m map[string]interface{}, kv ...interface{}) map[string]interface{} {
	out := map[string]interface{}{}
	for k, v := range m {
		out[k] = v
	}
	for i := 0; i+1 < len(kv); i += 2 {
		if kv[i+1] == deleteKey {
			delete(out, kv[i].(string))
			continue
		}
		out[kv[i].(string)] = kv[i+1]
	}
	return out
}

type deleteMarker struct{}

var deleteKey = deleteMarker{}

// ---- logs ----

type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Fprintf(&l.b, format+"\n", args...)
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// ---- contract shape check (AC-13) ----

// assertAlertRuleShape decodes one JSON object and checks it has exactly
// the 10 AlertRule fields with the contract's types and enums.
func assertAlertRuleShape(t *testing.T, raw json.RawMessage) {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("not an object: %s", raw)
	}
	want := []string{"id", "model_version_id", "feature_name", "metric_type", "threshold", "comparison", "suppression_window",
		"critical_threshold", "critical_after", "enabled"}
	if len(m) != len(want) {
		t.Fatalf("AlertRule has %d fields, want 10: %s", len(m), raw)
	}
	str := func(k string) string {
		var s string
		if err := json.Unmarshal(m[k], &s); err != nil {
			t.Fatalf("%s is not a string: %s", k, raw)
		}
		return s
	}
	for _, k := range want {
		if _, ok := m[k]; !ok {
			t.Fatalf("missing %s: %s", k, raw)
		}
	}
	if !isValidUUID(str("id")) || !isValidUUID(str("model_version_id")) || str("feature_name") == "" {
		t.Fatalf("ids/feature: %s", raw)
	}
	if !knownMetric(str("metric_type")) || !comparisons[str("comparison")] {
		t.Fatalf("enums: %s", raw)
	}
	var f float64
	var b bool
	if json.Unmarshal(m["threshold"], &f) != nil || json.Unmarshal(m["enabled"], &b) != nil {
		t.Fatalf("threshold/enabled types: %s", raw)
	}
	if string(m["suppression_window"]) != "null" {
		_ = str("suppression_window")
	}
}

func assertErrorShape(t *testing.T, body string, validation bool) {
	t.Helper()
	if validation {
		var v struct {
			Errors []map[string]string `json:"errors"`
		}
		dec := json.NewDecoder(strings.NewReader(body))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&v); err != nil || len(v.Errors) == 0 {
			t.Fatalf("not a ValidationError: %s", body)
		}
		for _, e := range v.Errors {
			if len(e) != 2 || e["field"] == "" || e["message"] == "" {
				t.Fatalf("bad ValidationError entry: %s", body)
			}
		}
		return
	}
	var e map[string]string
	if err := json.Unmarshal([]byte(body), &e); err != nil || len(e) != 1 || e["error"] == "" {
		t.Fatalf("not an Error body: %s", body)
	}
}
