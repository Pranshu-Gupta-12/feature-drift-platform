package main

// Usage end-to-end suite (Task 37, ADR-0027): predictions sent through the
// real gateway with API keys, counted by the billing service's meter from
// the real Kafka topic, read back through the gateway. The harness kills the
// meter when the suite asks for it, makes Kafka deliver every event again,
// and restarts it: the counts must stay exact. People are tokens minted by
// the harness's OIDC stub. Runs only when the harness has started everything
// (USAGE_E2E_URL set). Environment:
//
//	USAGE_E2E_URL         Envoy's listener
//	USAGE_E2E_MINT_URL    the OIDC stub's /mint; USAGE_E2E_AUD the audience
//	USAGE_E2E_SECRETS_OUT file the suite lists its API keys in
//	USAGE_E2E_DIR         signal files: the suite writes "tenants" and "crash";
//	                      the harness writes "down" and "restarted"
//	TEST_POSTGRES_OWNER_DSN  fixtures (as the table owner)

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type usageSummary struct {
	TenantID            string     `json:"tenant_id"`
	Period              string     `json:"period"`
	PredictionsIngested int64      `json:"predictions_ingested"`
	StorageBytes        int64      `json:"storage_bytes"`
	StorageMeasuredAt   *time.Time `json:"storage_measured_at"`
}

func (e *keysE2E) usage(t *testing.T, h map[string]string) usageSummary {
	t.Helper()
	r := e.send(t, http.MethodGet, "/v1/usage", h, nil)
	var u usageSummary
	if err := json.Unmarshal([]byte(r.body), &u); r.status != 200 || !r.upstream || err != nil {
		t.Fatalf("usage: %d %s", r.status, r.body)
	}
	return u
}

// sender is a tenant with an active model version and an ingest key.
type sender struct{ tenant, model, version, key string }

func (e *keysE2E) sender(t *testing.T, name string) sender {
	t.Helper()
	s := sender{tenant: e.tenant(t, name)}
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	s.key = "f37-" + hex.EncodeToString(b)
	e.secret(s.key)
	hash := sha256.Sum256([]byte(s.key))
	ctx := context.Background()
	if err := e.db.QueryRow(ctx, `INSERT INTO models (tenant_id, name) VALUES ($1::uuid, $2) RETURNING id::text`, s.tenant, name).Scan(&s.model); err != nil {
		t.Fatal(err)
	}
	if err := e.db.QueryRow(ctx, `INSERT INTO model_versions (model_id, tenant_id, version_label, feature_schema, status)
		VALUES ($1::uuid, $2::uuid, 'v1', '{"x":"number"}', 'active') RETURNING id::text`, s.model, s.tenant).Scan(&s.version); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(ctx, `INSERT INTO api_keys (tenant_id, hashed_key, scopes) VALUES ($1::uuid, $2, '{ingest}')`, s.tenant, hex.EncodeToString(hash[:])); err != nil {
		t.Fatal(err)
	}
	return s
}

func (e *keysE2E) predict(t *testing.T, s sender, n int) {
	t.Helper()
	for i := range n {
		r := e.send(t, http.MethodPost, "/v1/predictions", map[string]string{"X-Api-Key": s.key}, map[string]any{
			"model_id": s.model, "model_version_id": s.version,
			"events": []any{map[string]any{"features": map[string]any{"x": i}, "prediction": map[string]any{"score": 0.5}}},
		})
		if r.status != 202 {
			t.Fatalf("prediction %d: %d %s", i, r.status, r.body)
		}
	}
}

// T37: exact counts through a crash and a full redelivery; storage; who may
// read usage; another workspace's numbers stay its own.
func TestUsageE2E_CountsOnceStorageAndRoles(t *testing.T) {
	u := os.Getenv("USAGE_E2E_URL")
	if u == "" {
		t.Skip("USAGE_E2E_URL not set: the usage end-to-end suite runs in the harness only")
	}
	t.Setenv("APIKEYS_E2E_URL", u)
	t.Setenv("APIKEYS_E2E_MINT_URL", os.Getenv("USAGE_E2E_MINT_URL"))
	t.Setenv("APIKEYS_E2E_AUD", os.Getenv("USAGE_E2E_AUD"))
	t.Setenv("APIKEYS_E2E_SECRETS_OUT", os.Getenv("USAGE_E2E_SECRETS_OUT"))
	t.Setenv("APIKEYS_E2E_WINDOW", "24h")
	t.Setenv("APIKEYS_E2E_CACHE_TTL", "5m")
	e := setupKeysE2E(t)
	dir := os.Getenv("USAGE_E2E_DIR")
	signal := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	signalled := func(name string) func() bool {
		return func() bool { _, err := os.Stat(filepath.Join(dir, name)); return err == nil }
	}

	a, b := e.sender(t, "t37-a"), e.sender(t, "t37-b")
	ownerA, ownerB := e.bearer(t, a.tenant, "owner"), e.bearer(t, b.tenant, "owner")
	if got := e.usage(t, ownerA); got.TenantID != a.tenant || got.PredictionsIngested != 0 || got.StorageBytes != 0 || len(got.Period) != 7 {
		t.Fatalf("before any prediction: %+v", got)
	}

	count := func(h map[string]string, want int64) func() bool {
		return func() bool { return e.usage(t, h).PredictionsIngested == want }
	}
	e.predict(t, a, 40)
	e.predict(t, b, 7)
	if !waitUntil(90*time.Second, count(ownerA, 40)) || !waitUntil(30*time.Second, count(ownerB, 7)) {
		t.Fatalf("counted A %d of 40, B %d of 7", e.usage(t, ownerA).PredictionsIngested, e.usage(t, ownerB).PredictionsIngested)
	}

	// The meter is killed; ingestion does not notice; every event is then
	// delivered again from the start of the topic.
	signal("crash", "")
	if !waitUntil(30*time.Second, signalled("down")) {
		t.Fatal("the harness did not stop the meter")
	}
	e.predict(t, a, 20)
	if got := e.usage(t, ownerA).PredictionsIngested; got != 40 {
		t.Fatalf("counted %d while the meter was down", got)
	}
	if !waitUntil(150*time.Second, signalled("restarted")) {
		t.Fatal("the harness did not restart the meter")
	}
	if !waitUntil(120*time.Second, count(ownerA, 60)) {
		t.Fatalf("after the restart: counted A %d of 60", e.usage(t, ownerA).PredictionsIngested)
	}
	time.Sleep(5 * time.Second)
	if x, y := e.usage(t, ownerA).PredictionsIngested, e.usage(t, ownerB).PredictionsIngested; x != 60 || y != 7 {
		t.Fatalf("after the redelivery: A %d of 60, B %d of 7", x, y)
	}

	// The archived files are measured (the harness then compares the exact sizes).
	if !waitUntil(90*time.Second, func() bool { return e.usage(t, ownerA).StorageBytes > 0 && e.usage(t, ownerB).StorageBytes > 0 }) {
		t.Fatal("the stored data was not measured")
	}
	if e.usage(t, ownerA).StorageMeasuredAt == nil {
		t.Fatal("no measurement time")
	}

	for _, role := range []string{"admin", "billing_admin"} {
		if got := e.usage(t, e.bearer(t, a.tenant, role)); got.PredictionsIngested != 60 {
			t.Fatalf("%s: %+v", role, got)
		}
	}
	refused := map[string]map[string]string{
		"ml_engineer": e.bearer(t, a.tenant, "ml_engineer"), "viewer": e.bearer(t, a.tenant, "viewer"),
		"API key": {"X-Api-Key": a.key}, "nobody": nil,
	}
	for who, h := range refused {
		if r := e.send(t, http.MethodGet, "/v1/usage", h, nil); (r.status != 401 && r.status != 403) || r.upstream {
			t.Errorf("%s: %d upstream %v", who, r.status, r.upstream)
		}
	}
	signal("tenants", a.tenant+" "+b.tenant+"\n")
}
