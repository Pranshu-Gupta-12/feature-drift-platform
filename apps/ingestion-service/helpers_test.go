package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

const (
	tenantA  = "11111111-1111-4111-8111-111111111111"
	tenantB  = "22222222-2222-4222-8222-222222222222"
	modelA   = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	versionA = "a1a1a1a1-a1a1-4a1a-8a1a-a1a1a1a1a1a1"
	modelB   = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	versionB = "b1b1b1b1-b1b1-4b1b-8b1b-b1b1b1b1b1b1"
	missingV = "99999999-9999-4999-8999-999999999999"

	rawKeyTenantA = "fddp_test_valid_key_tenant_a_000000000000"
	rawKeyTenantB = "fddp_test_valid_key_tenant_b_000000000000"
	rawKeyRevoked = "fddp_test_revoked_key_00000000000000000000"
	rawKeyUnknown = "fddp_test_unknown_key_00000000000000000000"
)

func schemaFixture(versionID, modelID string) *ModelVersionSchema {
	return &ModelVersionSchema{
		ModelVersionID:   versionID,
		ModelID:          modelID,
		FeatureSchema:    json.RawMessage(`{"age":"number","country":"string","is_member":"boolean","embedding":"number-array"}`),
		PredictionSchema: json.RawMessage(`{"score":"number","label":"string"}`),
	}
}

// fakeRepo emulates RLS: rows are keyed by (tenant, version), so a
// lookup under the wrong tenant behaves exactly like a missing row.
type fakeRepo struct {
	mu    sync.Mutex
	rows  map[string]*ModelVersionSchema // key: tenant + "/" + version
	calls int
	err   error
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{rows: map[string]*ModelVersionSchema{
		tenantA + "/" + versionA: schemaFixture(versionA, modelA),
		tenantB + "/" + versionB: schemaFixture(versionB, modelB),
	}}
}

func (f *fakeRepo) GetModelVersionSchema(_ context.Context, tenantID, versionID string) (*ModelVersionSchema, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	s, ok := f.rows[tenantID+"/"+versionID]
	if !ok {
		return nil, ErrNotFound
	}
	cp := *s
	return &cp, nil
}

func (f *fakeRepo) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

type publishedRecord struct {
	key, value []byte
	headers    map[string]string
}

// fakePublisher records publishes; err forces a failure; block (if
// non-nil) is waited on before Publish returns, to prove ordering.
type fakePublisher struct {
	mu      sync.Mutex
	records []publishedRecord
	err     error
	block   chan struct{}
	entered chan struct{}
}

func (p *fakePublisher) Publish(_ context.Context, key, value []byte, headers map[string]string) error {
	if p.entered != nil {
		close(p.entered)
	}
	if p.block != nil {
		<-p.block
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	p.records = append(p.records, publishedRecord{key: key, value: value, headers: headers})
	return nil
}

func (p *fakePublisher) Records() []publishedRecord {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]publishedRecord(nil), p.records...)
}

// seedAPIKey writes the exact cache entry packages/auth-middleware's
// apiKeyCache reads ("apikey:<sha256 hex>" → JSON), so the REAL
// APIKeyAuthenticator resolves it without a database round-trip.
func seedAPIKey(t *testing.T, mr *miniredis.Miniredis, rawKey, keyID, tenantID string, revoked bool) {
	t.Helper()
	val, _ := json.Marshal(map[string]interface{}{
		"id": keyID, "tenant_id": tenantID, "scopes": []string{"ingest"}, "revoked": revoked,
	})
	if err := mr.Set("apikey:"+authmiddleware.HashKey(rawKey), string(val)); err != nil {
		t.Fatal(err)
	}
}

type testEnv struct {
	mr        *miniredis.Miniredis
	rdb       *redis.Client
	repo      *fakeRepo
	publisher *fakePublisher
	handlers  *handlers
	server    http.Handler
}

// newTestEnv wires the production server with the REAL
// authmiddleware.APIKeyAuthenticator + Middleware. Its PostgreSQL pool
// points at an unreachable address, so any key not seeded in Redis
// fails lookup and is rejected — exactly as an unknown key would be.
func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	pool, err := pgxpool.New(context.Background(), "postgres://nobody@127.0.0.1:1/none?connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	seedAPIKey(t, mr, rawKeyTenantA, "key-a", tenantA, false)
	seedAPIKey(t, mr, rawKeyTenantB, "key-b", tenantB, false)
	seedAPIKey(t, mr, rawKeyRevoked, "key-r", tenantA, true)

	repo := newFakeRepo()
	pub := &fakePublisher{}
	resolver := &schemaResolver{cache: newRedisSchemaCache(rdb, time.Minute), repo: repo}
	h := newHandlers(resolver, pub, 0)
	h.newEventID = func() string { return "0f0f0f0f-0f0f-4f0f-8f0f-0f0f0f0f0f0f" }
	auth := authmiddleware.NewAPIKeyAuthenticator(pool, rdb, time.Minute)
	return &testEnv{mr: mr, rdb: rdb, repo: repo, publisher: pub, handlers: h, server: newServer(h, auth)}
}

func validBody(modelID, versionID string) map[string]interface{} {
	return map[string]interface{}{
		"model_id":         modelID,
		"model_version_id": versionID,
		"events": []interface{}{map[string]interface{}{
			"features":     map[string]interface{}{"age": 42, "country": "IN", "is_member": true, "embedding": []float64{0.1, 0.2}},
			"prediction":   map[string]interface{}{"score": 0.87, "label": "approve"},
			"ground_truth": map[string]interface{}{"label": "approve"},
		}},
	}
}

func doRequest(t *testing.T, h http.Handler, apiKey string, body interface{}) *httptest.ResponseRecorder {
	t.Helper()
	var buf []byte
	switch b := body.(type) {
	case string:
		buf = []byte(b)
	case []byte:
		buf = b
	default:
		var err error
		if buf, err = json.Marshal(b); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/predictions", bytes.NewReader(buf))
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("X-Api-Key", apiKey)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decodeValidation(t *testing.T, rec *httptest.ResponseRecorder) []fieldError {
	t.Helper()
	var body validationErrorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode validation body %q: %v", rec.Body.String(), err)
	}
	return body.Errors
}

func hasFieldError(errs []fieldError, field, msgSubstr string) bool {
	for _, e := range errs {
		if e.Field == field && strings.Contains(e.Message, msgSubstr) {
			return true
		}
	}
	return false
}

// captureLogs redirects the standard logger for the test's duration.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &buf
}

var errBoom = errors.New("boom")
