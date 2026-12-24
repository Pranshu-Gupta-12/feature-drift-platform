package main

// Task 39E (ADR-0033): a signed-in person who may create model versions may
// upload files; predictions and labels stay with API keys.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
	rbacpolicy "github.com/feature-drift-platform/packages/rbac-policy"
)

// stubPerson stands for the OIDC authenticator: the bearer value is the role.
type stubPerson struct{}

func (stubPerson) Authenticate(r *http.Request) (*authmiddleware.Principal, error) {
	role, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || role == "" {
		return nil, errAmbiguousCredentials
	}
	return &authmiddleware.Principal{TenantID: tenantA, Subject: "sub", Role: role, AuthMethod: "oidc", Scopes: []string{"ingest"}}, nil
}

func personEnv(t *testing.T) (*testEnv, *fakeStore, *fakeBatchRepo) {
	t.Helper()
	env, st, repo := batchEnv(t)
	env.handlers.rbac = rbacpolicy.MustLoad()
	env.handlers.labels = &fakePublisher{}
	pool, err := pgxpool.New(context.Background(), "postgres://nobody@127.0.0.1:1/none?connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	keys := authmiddleware.NewAPIKeyAuthenticator(pool, env.rdb, time.Minute)
	env.server = newServer(env.handlers, &compositeAuthenticator{apiKey: keys, oidc: stubPerson{}})
	return env, st, repo
}

func asPerson(env *testEnv, method, path, role, body string, more ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if role != "" {
		req.Header.Set("Authorization", "Bearer "+role)
	}
	for i := 0; i < len(more); i += 2 {
		req.Header.Add(more[i], more[i+1])
	}
	rec := httptest.NewRecorder()
	env.server.ServeHTTP(rec, req)
	return rec
}

func TestPersonUpload_RolesAndCredentials(t *testing.T) {
	env, _, _ := personEnv(t)
	file := `{"format":"csv","size_bytes":12}`
	for role, want := range map[string]int{"owner": 201, "admin": 201, "ml_engineer": 201, "viewer": 403, "billing_admin": 403, "nobody": 403} {
		if r := asPerson(env, "POST", batchPath+"/files", role, file); r.Code != want {
			t.Errorf("%s asks for a link: %d %s, want %d", role, r.Code, r.Body, want)
		}
		other := map[bool]int{true: 404, false: 403}[want == 201]
		if r := asPerson(env, "GET", batchPath+"/"+uuid.NewString(), role, ""); r.Code != other {
			t.Errorf("%s reads a missing job: %d, want %d", role, r.Code, other)
		}
	}
	if code, _, raw := call(t, env, "POST", batchPath+"/files", rawKeyTenantA, map[string]any{"format": "csv", "size_bytes": 12}); code != 201 {
		t.Errorf("an API key still works: %d %s", code, raw)
	}
	if r := asPerson(env, "POST", batchPath+"/files", "owner", file, "X-Api-Key", rawKeyTenantA); r.Code != 401 {
		t.Errorf("both credentials: %d", r.Code)
	}
	if r := asPerson(env, "POST", batchPath+"/files", "owner", file, "Authorization", "Bearer owner"); r.Code != 401 {
		t.Errorf("two bearer tokens: %d", r.Code)
	}
	if r := asPerson(env, "POST", batchPath+"/files", "", file); r.Code != 401 {
		t.Errorf("no credential: %d", r.Code)
	}
	// without the policy no person is let in
	env.handlers.rbac = nil
	if r := asPerson(env, "POST", batchPath+"/files", "owner", file); r.Code != 403 {
		t.Errorf("no policy: %d", r.Code)
	}
}

// An owner whose token even carries "ingest" as a scope still may not send
// predictions or labels: those operations are for API keys.
func TestPersonUpload_PredictionsAndLabelsStayWithKeys(t *testing.T) {
	env, _, _ := personEnv(t)
	for _, p := range []string{"/v1/predictions", "/v1/ground-truth"} {
		if r := asPerson(env, "POST", p, "owner", `{}`); r.Code != 401 {
			t.Errorf("POST %s: %d %s, want 401 as from the gateway", p, r.Code, r.Body)
		}
	}
	if n := len(env.publisher.Records()); n != 0 {
		t.Errorf("%d events published", n)
	}
}

// With batch upload switched off, a person who may upload is told so (503):
// a 401 would send the dashboard back to Sign in (run #70).
func TestPersonUpload_SwitchedOff(t *testing.T) {
	env, _, _ := personEnv(t)
	env.handlers.batch = nil
	for role, want := range map[string]int{"owner": 503, "admin": 503, "ml_engineer": 503, "viewer": 403, "billing_admin": 403, "": 401} {
		for _, op := range [][2]string{{"POST", batchPath + "/files"}, {"POST", batchPath}, {"GET", batchPath + "/x"}} {
			if r := asPerson(env, op[0], op[1], role, `{}`); r.Code != want {
				t.Errorf("%q %s %s: %d, want %d", role, op[0], op[1], r.Code, want)
			}
		}
	}
}

// People are recognised whenever an issuer is configured; without one only
// API keys are, as before Task 39E.
func TestWithPeople(t *testing.T) {
	keys := stubPerson{}
	t.Setenv("BATCH_UPLOAD_ENABLED", "false")
	t.Setenv("OIDC_ISSUER_URL", "")
	if a, rbac, err := withPeople(context.Background(), keys); err != nil || a != authmiddleware.Authenticator(keys) || rbac != nil {
		t.Errorf("no issuer: %T %v %v", a, rbac, err)
	}
	var issuer *httptest.Server
	issuer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"issuer":%q,"authorization_endpoint":%q,"token_endpoint":%q,"jwks_uri":%q,"id_token_signing_alg_values_supported":["RS256"]}`,
			issuer.URL, issuer.URL+"/a", issuer.URL+"/t", issuer.URL+"/k")
	}))
	defer issuer.Close()
	t.Setenv("OIDC_ISSUER_URL", issuer.URL)
	t.Setenv("OIDC_CLIENT_ID", "fddp")
	a, rbac, err := withPeople(context.Background(), keys)
	if _, both := a.(*compositeAuthenticator); err != nil || !both || rbac == nil || !rbac.Authorize("owner", modelVersionResource, actionCreate) {
		t.Errorf("with an issuer: %T %v %v", a, rbac, err)
	}
	issuer.Close()
	if _, _, err := withPeople(context.Background(), keys); err == nil {
		t.Error("an issuer that cannot be reached must stop the start")
	}
}

func TestArchivePrefix(t *testing.T) {
	at := func(s string) *time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return &v
	}
	base := "s3://raw/tenant_id=" + tenantA + "/"
	for name, c := range map[string]struct {
		status     string
		rows       int64
		start, end *time.Time
		want       string
	}{
		"one day":             {"completed", 5, at("2026-12-24T10:00:00Z"), at("2026-12-24T10:05:00Z"), base + "date=2026-12-24/"},
		"another time zone":   {"completed", 5, at("2026-12-25T01:00:00+05:30"), at("2026-12-25T01:05:00+05:30"), base + "date=2026-12-24/"},
		"across midnight":     {"completed", 5, at("2026-12-24T23:50:00Z"), at("2026-12-25T00:10:00Z"), base},
		"just after midnight": {"completed", 5, at("2026-12-25T00:00:20Z"), at("2026-12-25T00:01:00Z"), base},
		"no accepted row":     {"completed", 0, at("2026-12-24T10:00:00Z"), at("2026-12-24T10:05:00Z"), ""},
		"failed":              {"failed", 5, at("2026-12-24T10:00:00Z"), at("2026-12-24T10:05:00Z"), ""},
		"running":             {"running", 5, at("2026-12-24T10:00:00Z"), nil, ""},
	} {
		got := archivePrefix("raw", tenantA, &batchJobRow{Status: c.status, RowsAccepted: c.rows, StartedAt: c.start, FinishedAt: c.end})
		if (got == nil) != (c.want == "") || (got != nil && *got != c.want) {
			t.Errorf("%s: got %v, want %q", name, got, c.want)
		}
	}
}

// The job as a person reads it carries the place, in the setting's bucket.
func TestPersonUpload_JobShowsArchivePrefix(t *testing.T) {
	env, _, repo := personEnv(t)
	env.handlers.batch.cfg.ArchiveBucket = "raw-test"
	s, id := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC), uuid.NewString()
	e := s.Add(time.Minute)
	repo.jobs[tenantA+"/k"] = &batchJobRow{ID: id, ModelID: modelA, ModelVersionID: versionA, Status: "completed", RowsAccepted: 3,
		Errors: []byte(`[]`), CreatedAt: s, StartedAt: &s, FinishedAt: &e}
	r := asPerson(env, "GET", batchPath+"/"+id, "ml_engineer", "")
	if r.Code != 200 || !strings.Contains(r.Body.String(), `"archive_prefix":"s3://raw-test/tenant_id=`+tenantA+`/date=2026-12-24/"`) {
		t.Fatalf("%d %s", r.Code, r.Body)
	}
}
