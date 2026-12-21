package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// r7 ticket 12: request bodies are capped at maxBodyBytes (400, nothing stored).
func TestCreateModel_OversizedBody_Returns400(t *testing.T) {
	repo := newFakeRepository()
	srv := newTestServer(ownerPrincipal(testTenantA), withRepository(repo))
	big := `{"name":"m","description":"` + strings.Repeat("x", int(maxBodyBytes)) + `"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/models", bytes.NewReader([]byte(big)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if got := doJSON(t, srv, "GET", "/v1/models", nil); strings.Contains(got.Body.String(), `"name":"m"`) {
		t.Fatal("oversized request stored a model")
	}
}

// r7 ticket 15: a schema must map field names to a type the ingestion and
// alert-rule services understand.
func TestModelVersionCreateRequest_SchemaShape(t *testing.T) {
	cases := []struct {
		name, feature, prediction string
		ok                        bool
	}{
		{"all supported types", `{"a":"number","b":"string","c":"boolean","d":"number-array"}`, `{"score":"number"}`, true},
		{"empty schema", `{}`, ``, true},
		{"nested definition", `{"a":{"type":"number"}}`, ``, false},
		{"unknown type name", `{"a":"int"}`, ``, false},
		{"non-string type", `{"a":1}`, ``, false},
		{"empty field name", `{"":"number"}`, ``, false},
		{"bad prediction schema", `{"a":"number"}`, `{"score":"float"}`, false},
	}
	for _, c := range cases {
		req := modelVersionCreateRequest{VersionLabel: "v1", FeatureSchema: []byte(c.feature)}
		if c.prediction != "" {
			req.PredictionSchema = []byte(c.prediction)
		}
		errs := req.validate()
		if (len(errs) == 0) != c.ok {
			t.Errorf("%s: errors = %v, want ok=%v", c.name, errs, c.ok)
		}
	}
}
