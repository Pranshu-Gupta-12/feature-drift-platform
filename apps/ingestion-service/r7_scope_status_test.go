package main

import (
	"encoding/json"
	"net/http"
	"testing"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// r7 ticket 16: only keys with the "ingest" scope may send predictions.
func TestAuth_KeyWithoutIngestScopeIs403(t *testing.T) {
	env := newTestEnv(t)
	const rawReadOnly = "fddp_test_query_only_key_0000000000000000"
	val, _ := json.Marshal(map[string]interface{}{
		"id": "key-q", "tenant_id": tenantA, "scopes": []string{"query:read"}, "revoked": false,
	})
	if err := env.mr.Set("apikey:"+authmiddleware.HashKey(rawReadOnly), string(val)); err != nil {
		t.Fatal(err)
	}
	rec := doRequest(t, env.server, rawReadOnly, validBody(modelA, versionA))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body=%s", rec.Code, rec.Body.String())
	}
	if len(env.publisher.Records()) != 0 {
		t.Fatal("a key without the ingest scope published an event")
	}
	if rec := doRequest(t, env.server, rawKeyTenantA, validBody(modelA, versionA)); rec.Code != http.StatusAccepted {
		t.Fatalf("ingest-scoped key: status = %d", rec.Code)
	}
}

// r7 ticket 17: a deprecated model version no longer accepts predictions.
func TestValidation_DeprecatedVersionIs400(t *testing.T) {
	env := newTestEnv(t)
	env.repo.mu.Lock()
	env.repo.rows[tenantA+"/"+versionA].Status = "deprecated"
	env.repo.mu.Unlock()
	rec := doRequest(t, env.server, rawKeyTenantA, validBody(modelA, versionA))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	if !hasFieldError(decodeValidation(t, rec), "model_version_id", "deprecated") {
		t.Fatalf("missing deprecated error: %s", rec.Body.String())
	}
	if len(env.publisher.Records()) != 0 {
		t.Fatal("a deprecated version published an event")
	}
}
