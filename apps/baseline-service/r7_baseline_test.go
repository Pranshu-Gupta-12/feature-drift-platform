package main

import (
	"net/http"
	"strings"
	"testing"
)

// r7 ticket 21: a pointer into another tenant's tenant_id= partition is refused.
func TestCreate_PointerIntoAnotherTenantsArchiveIs400(t *testing.T) {
	repo := newFakeRepo()
	srv := newTestServer(repo, human(tenantA, "owner"))
	foreign := "s3://fddp-raw-predictions/tenant_id=" + tenantB + "/date=2026-10-04/predictions.raw-p00000-1-2.parquet"
	rec := do(t, srv, http.MethodPost, createPath(modelA, versionA), staticBody(foreign))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	if repo.calls != 0 {
		t.Fatal("repository called for a refused pointer")
	}
	own := "s3://fddp-raw-predictions/tenant_id=" + strings.ToUpper(tenantA) + "/date=2026-10-04/x.parquet"
	if rec := do(t, srv, http.MethodPost, createPath(modelA, versionA), staticBody(own)); rec.Code != http.StatusCreated {
		t.Fatalf("own tenant pointer: status = %d; body=%s", rec.Code, rec.Body.String())
	}
}

func TestPointerTenantProblem(t *testing.T) {
	cases := map[string]bool{ // pointer -> allowed for tenantA
		pointerA:                                       true,
		"s3://b/tenant_id=" + tenantA + "/x":           true,
		"s3://b/TENANT_ID=" + tenantB + "/x":           false,
		"s3://b/data/tenant_id=" + tenantB + "/d/x.pq": false,
		"s3://b/tenant_id=/x":                          false,
		"s3://b/tenant=" + tenantB + "/x":              true, // not the archive's partition name
	}
	for p, ok := range cases {
		if err := pointerTenantProblem(p, tenantA); (err == nil) != ok {
			t.Errorf("%s: err = %v, want allowed=%v", p, err, ok)
		}
	}
}

// r7 ticket 19: an upper-case model id in the URL must find the version
// (PostgreSQL returns lower case). Real database; skipped without one.
func TestIntegration_UpperCaseModelIDCreates(t *testing.T) {
	e := newE2E(t)
	a := seed(t, e.pool)
	tok := e.iss.token(t, e.iss.key, e.iss.claims(a.tenant, "ml_engineer"))
	code, body := e.call(t, http.MethodPost, createPath(strings.ToUpper(a.model), strings.ToUpper(a.version)), tok, staticBody(pointerA))
	if code != http.StatusCreated {
		t.Fatalf("upper-case ids: %d %s", code, body)
	}
}
