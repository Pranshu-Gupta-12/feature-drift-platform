package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/feature-drift-platform/apps/ingestion-service/gen/eventsv1"
	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// ---- Authentication (real APIKeyAuthenticator + Middleware) ----

func TestAuth_MissingAPIKey(t *testing.T) {
	env := newTestEnv(t)
	rec := doRequest(t, env.server, "", validBody(modelA, versionA))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if len(env.publisher.Records()) != 0 {
		t.Fatal("unauthenticated request must not publish")
	}
}

func TestAuth_InvalidAPIKey(t *testing.T) {
	env := newTestEnv(t)
	rec := doRequest(t, env.server, rawKeyUnknown, validBody(modelA, versionA))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
}

func TestAuth_RevokedAPIKey(t *testing.T) {
	env := newTestEnv(t)
	rec := doRequest(t, env.server, rawKeyRevoked, validBody(modelA, versionA))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
}

func TestAuth_ValidAPIKey(t *testing.T) {
	env := newTestEnv(t)
	rec := doRequest(t, env.server, rawKeyTenantA, validBody(modelA, versionA))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202; body=%s", rec.Code, rec.Body.String())
	}
	var body ingestAcceptedBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.EventID == "" {
		t.Fatalf("bad 202 body %q", rec.Body.String())
	}
}

// The handler reads tenant identity only from the Principal placed in
// the context by the middleware, and refuses to run without one.
func TestAuth_PrincipalExtractionAndTenantSource(t *testing.T) {
	env := newTestEnv(t)
	// Handler called directly with no Principal → 401.
	rec := doRequest(t, http.HandlerFunc(env.handlers.IngestPredictions), "", validBody(modelA, versionA))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no principal: status = %d, want 401", rec.Code)
	}

	// Principal injected directly → its TenantID lands in the event.
	withPrincipal := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(authmiddleware.WithPrincipal(r.Context(), &authmiddleware.Principal{TenantID: tenantB, AuthMethod: "api_key", Scopes: []string{"ingest"}}))
		env.handlers.IngestPredictions(w, r)
	})
	rec = doRequest(t, withPrincipal, "", validBody(modelB, versionB))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
	}
	ev := lastEvent(t, env)
	if ev.GetMetadata().GetTenantId() != tenantB {
		t.Fatalf("tenant_id = %q, want %q", ev.GetMetadata().GetTenantId(), tenantB)
	}
}

func lastEvent(t *testing.T, env *testEnv) *eventsv1.PredictionEvent {
	t.Helper()
	recs := env.publisher.Records()
	if len(recs) == 0 {
		t.Fatal("nothing published")
	}
	var ev eventsv1.PredictionEvent
	if err := proto.Unmarshal(recs[len(recs)-1].value, &ev); err != nil {
		t.Fatal(err)
	}
	return &ev
}

// ---- HTTP structural validation ----

func TestHTTP_BadRequests(t *testing.T) {
	oneEvent := validBody(modelA, versionA)["events"]
	twoEvents := []interface{}{oneEvent.([]interface{})[0], oneEvent.([]interface{})[0]}
	cases := []struct {
		name  string
		body  interface{}
		field string
		msg   string
	}{
		{"malformed json", `{"model_id": `, "body", "valid JSON"},
		{"non-object body", `[1,2]`, "body", "JSON object"},
		{"missing model_id", map[string]interface{}{"model_version_id": versionA, "events": oneEvent}, "model_id", "required"},
		{"missing model_version_id", map[string]interface{}{"model_id": modelA, "events": oneEvent}, "model_version_id", "required"},
		{"invalid model_id uuid", map[string]interface{}{"model_id": "not-a-uuid", "model_version_id": versionA, "events": oneEvent}, "model_id", "valid UUID"},
		{"invalid version uuid", map[string]interface{}{"model_id": modelA, "model_version_id": "1234", "events": oneEvent}, "model_version_id", "valid UUID"},
		{"non-string model_id", map[string]interface{}{"model_id": 7, "model_version_id": versionA, "events": oneEvent}, "model_id", "string"},
		{"missing events", map[string]interface{}{"model_id": modelA, "model_version_id": versionA}, "events", "required"},
		{"null events", map[string]interface{}{"model_id": modelA, "model_version_id": versionA, "events": nil}, "events", "required"},
		{"events not array", map[string]interface{}{"model_id": modelA, "model_version_id": versionA, "events": map[string]int{"a": 1}}, "events", "array"},
		{"empty events", map[string]interface{}{"model_id": modelA, "model_version_id": versionA, "events": []interface{}{}}, "events", "exactly one"},
		{"multiple events", map[string]interface{}{"model_id": modelA, "model_version_id": versionA, "events": twoEvents}, "events", "exactly one"},
		{"event not object", map[string]interface{}{"model_id": modelA, "model_version_id": versionA, "events": []interface{}{5}}, "events[0]", "JSON object"},
		{"missing features", map[string]interface{}{"model_id": modelA, "model_version_id": versionA, "events": []interface{}{map[string]interface{}{"prediction": map[string]interface{}{"score": 1}}}}, "events[0].features", "required"},
		{"missing prediction", map[string]interface{}{"model_id": modelA, "model_version_id": versionA, "events": []interface{}{map[string]interface{}{"features": map[string]interface{}{"age": 1}}}}, "events[0].prediction", "required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			rec := doRequest(t, env.server, rawKeyTenantA, tc.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
			}
			if errs := decodeValidation(t, rec); !hasFieldError(errs, tc.field, tc.msg) {
				t.Fatalf("want error on %q containing %q, got %+v", tc.field, tc.msg, errs)
			}
			if len(env.publisher.Records()) != 0 {
				t.Fatal("invalid request must not publish")
			}
			if env.repo.Calls() != 0 {
				t.Fatal("structurally invalid request must not reach the schema lookup")
			}
		})
	}
}

func TestHTTP_OversizedBody(t *testing.T) {
	env := newTestEnv(t)
	env.handlers.maxBodyBytes = 256
	body := validBody(modelA, versionA)
	body["padding"] = strings.Repeat("x", 1024)
	rec := doRequest(t, env.server, rawKeyTenantA, body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if errs := decodeValidation(t, rec); !hasFieldError(errs, "body", "byte limit") {
		t.Fatalf("got %+v", errs)
	}
}

func TestHTTP_SchemaValidationFailureIs400(t *testing.T) {
	env := newTestEnv(t)
	body := validBody(modelA, versionA)
	body["events"].([]interface{})[0].(map[string]interface{})["features"].(map[string]interface{})["age"] = "forty-two"
	rec := doRequest(t, env.server, rawKeyTenantA, body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if errs := decodeValidation(t, rec); !hasFieldError(errs, "events[0].features.age", "expected number, got string") {
		t.Fatalf("got %+v", errs)
	}
}

func TestHTTP_UnsupportedRegisteredSchemaIs400(t *testing.T) {
	env := newTestEnv(t)
	env.repo.rows[tenantA+"/"+versionA].FeatureSchema = json.RawMessage(`{"age":"float128"}`)
	rec := doRequest(t, env.server, rawKeyTenantA, validBody(modelA, versionA))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if errs := decodeValidation(t, rec); !hasFieldError(errs, "model_version_id", "unsupported type") {
		t.Fatalf("got %+v", errs)
	}
}

func TestHTTP_SchemaLookupFailureIsNot202(t *testing.T) {
	env := newTestEnv(t)
	env.repo.err = errBoom
	rec := doRequest(t, env.server, rawKeyTenantA, validBody(modelA, versionA))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}

// ---- Tenant isolation ----

func TestTenant_SameTenantVersion(t *testing.T) {
	env := newTestEnv(t)
	if rec := doRequest(t, env.server, rawKeyTenantA, validBody(modelA, versionA)); rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
	}
}

func TestTenant_NonexistentAndCrossTenantAreIndistinguishable404(t *testing.T) {
	env := newTestEnv(t)
	missing := doRequest(t, env.server, rawKeyTenantA, validBody(modelA, missingV))
	cross := doRequest(t, env.server, rawKeyTenantA, validBody(modelB, versionB)) // tenant B's version
	for name, rec := range map[string]*httptest.ResponseRecorder{"missing": missing, "cross-tenant": cross} {
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s: status = %d, want 404", name, rec.Code)
		}
	}
	if missing.Body.String() != cross.Body.String() {
		t.Fatalf("404 bodies differ (leaks existence): %q vs %q", missing.Body.String(), cross.Body.String())
	}
	if len(env.publisher.Records()) != 0 {
		t.Fatal("404 must not publish")
	}
	// Tenant B's own key still works for the same version.
	if rec := doRequest(t, env.server, rawKeyTenantB, validBody(modelB, versionB)); rec.Code != http.StatusAccepted {
		t.Fatalf("tenant B own version: status = %d", rec.Code)
	}
}

func TestTenant_VersionUnderDifferentModelIs404(t *testing.T) {
	env := newTestEnv(t)
	rec := doRequest(t, env.server, rawKeyTenantA, validBody(modelB, versionA))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}

func TestTenant_ClientCannotOverrideTenant(t *testing.T) {
	env := newTestEnv(t)
	body := validBody(modelA, versionA)
	body["tenant_id"] = tenantB
	body["metadata"] = map[string]string{"tenant_id": tenantB, "event_id": "client-chosen"}
	body["events"].([]interface{})[0].(map[string]interface{})["tenant_id"] = tenantB
	req := httptest.NewRequest(http.MethodPost, "/v1/predictions", strings.NewReader(mustJSON(t, body)))
	req.Header.Set("X-Api-Key", rawKeyTenantA)
	req.Header.Set("X-Tenant-Id", tenantB)
	rec := httptest.NewRecorder()
	env.server.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
	}
	ev := lastEvent(t, env)
	if got := ev.GetMetadata().GetTenantId(); got != tenantA {
		t.Fatalf("tenant_id = %q, want authenticated tenant %q", got, tenantA)
	}
	if ev.GetMetadata().GetEventId() == "client-chosen" {
		t.Fatal("event_id must be server-generated")
	}
	// Spoofing tenant B cannot reach tenant B's model version either.
	if rec := doRequest(t, env.server, rawKeyTenantA, map[string]interface{}{
		"tenant_id": tenantB, "model_id": modelB, "model_version_id": versionB,
		"events": validBody(modelB, versionB)["events"],
	}); rec.Code != http.StatusNotFound {
		t.Fatalf("spoofed cross-tenant: status = %d, want 404", rec.Code)
	}
}

func mustJSON(t *testing.T, v interface{}) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// ---- Kafka interaction at the handler level ----

func TestKafka_HandlerPublishesKeyValueAndHeaders(t *testing.T) {
	env := newTestEnv(t)
	req := httptest.NewRequest(http.MethodPost, "/v1/predictions", strings.NewReader(mustJSON(t, validBody(modelA, versionA))))
	req.Header.Set("X-Api-Key", rawKeyTenantA)
	req.Header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	rec := httptest.NewRecorder()
	env.server.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d", rec.Code)
	}
	r := env.publisher.Records()[0]
	if string(r.key) != string(partitionKey(tenantA, modelA)) {
		t.Fatalf("key = %q, want hash(tenant, model)", r.key)
	}
	if r.headers["trace_id"] != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("trace header = %q", r.headers["trace_id"])
	}
	ev := lastEvent(t, env)
	if ev.GetMetadata().GetTraceId() != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("trace_id = %q", ev.GetMetadata().GetTraceId())
	}
	var body ingestAcceptedBody
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body.EventID != ev.GetMetadata().GetEventId() {
		t.Fatalf("response event_id %q != published %q", body.EventID, ev.GetMetadata().GetEventId())
	}
}

func TestKafka_ProducerFailureIsNot202(t *testing.T) {
	env := newTestEnv(t)
	env.publisher.err = errBoom
	rec := doRequest(t, env.server, rawKeyTenantA, validBody(modelA, versionA))
	if rec.Code == http.StatusAccepted {
		t.Fatal("must not return 202 when Kafka produce fails")
	}
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "event_id") {
		t.Fatal("failure response must not carry an event_id")
	}
}

// The response must not be written until Publish has returned.
func TestKafka_AcknowledgementBefore202(t *testing.T) {
	env := newTestEnv(t)
	env.publisher.block = make(chan struct{})
	env.publisher.entered = make(chan struct{})
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/v1/predictions", strings.NewReader(mustJSON(t, validBody(modelA, versionA))))
		req.Header.Set("X-Api-Key", rawKeyTenantA)
		env.server.ServeHTTP(rec, req)
		close(done)
	}()
	select {
	case <-env.publisher.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("publish never started")
	}
	time.Sleep(50 * time.Millisecond)
	select {
	case <-done:
		t.Fatal("handler returned before the Kafka acknowledgement")
	default:
	}
	close(env.publisher.block)
	<-done
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d", rec.Code)
	}
}

// ---- Security: secrets never logged ----

func TestSecurity_NoAPIKeyOrTokenLogging(t *testing.T) {
	logs := captureLogs(t)
	env := newTestEnv(t)
	bearer := "Bearer eyJhbGciOiJSUzI1NiJ9.secret-token-payload.sig"
	for _, key := range []string{rawKeyTenantA, rawKeyUnknown, rawKeyRevoked} {
		req := httptest.NewRequest(http.MethodPost, "/v1/predictions", strings.NewReader(mustJSON(t, validBody(modelA, versionA))))
		req.Header.Set("X-Api-Key", key)
		req.Header.Set("Authorization", bearer)
		env.server.ServeHTTP(httptest.NewRecorder(), req)
	}
	// Exercise the error-logging paths too.
	env.repo.err = errBoom
	env.mr.FlushAll()
	seedAPIKey(t, env.mr, rawKeyTenantA, "key-a", tenantA, false)
	doRequest(t, env.server, rawKeyTenantA, validBody(modelA, versionA))
	env.repo.err = nil
	env.publisher.err = errBoom
	doRequest(t, env.server, rawKeyTenantA, validBody(modelA, versionA))

	out := logs.String()
	if out == "" {
		t.Fatal("expected error paths to log something")
	}
	for _, secret := range []string{rawKeyTenantA, rawKeyUnknown, rawKeyRevoked, "secret-token-payload", authmiddlewareHash(rawKeyTenantA)} {
		if strings.Contains(out, secret) {
			t.Fatalf("log output contains secret material %q:\n%s", secret, out)
		}
	}
}

func authmiddlewareHash(k string) string { return authmiddleware.HashKey(k) }
