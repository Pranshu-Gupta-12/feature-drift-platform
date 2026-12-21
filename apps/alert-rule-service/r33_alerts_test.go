package main

// Task 33 (ADR-0023): GET /v1/alerts and PATCH /v1/alerts/{id} through the
// real OIDC middleware and the real RBAC policy, on the fake repository.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/feature-drift-platform/packages/audit"
	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

type fakeAlert struct {
	tenant string
	alert  Alert
}

// ListAlerts emulates the repository: the tenant's alerts only, the
// filters, newest first by (triggered_at, id), keyset after the cursor.
func (f *fakeRepo) ListAlerts(_ context.Context, tenantID string, flt AlertFilter) ([]Alert, *alertCursor, error) {
	f.calls.Add(1)
	if f.err != nil {
		return nil, nil, f.err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var all []Alert
	for _, fa := range f.alerts {
		a := fa.alert
		if fa.tenant != tenantID ||
			(flt.ModelID != "" && a.ModelID != flt.ModelID) ||
			(flt.ModelVersionID != "" && a.ModelVersionID != flt.ModelVersionID) ||
			(flt.Severity != "" && a.Severity != flt.Severity) ||
			(flt.Status != "" && a.Status != flt.Status) ||
			(flt.From != nil && a.TriggeredAt.Before(*flt.From)) ||
			(flt.To != nil && !a.TriggeredAt.Before(*flt.To)) {
			continue
		}
		all = append(all, a)
	}
	sort.Slice(all, func(i, j int) bool {
		if !all[i].TriggeredAt.Equal(all[j].TriggeredAt) {
			return all[i].TriggeredAt.After(all[j].TriggeredAt)
		}
		return all[i].ID > all[j].ID
	})
	var page []Alert
	for _, a := range all {
		if c := flt.After; c != nil && !(a.TriggeredAt.Before(c.TriggeredAt) || (a.TriggeredAt.Equal(c.TriggeredAt) && a.ID < c.ID)) {
			continue
		}
		page = append(page, a)
	}
	var next *alertCursor
	if len(page) > flt.Limit {
		page = page[:flt.Limit]
		next = &alertCursor{TriggeredAt: page[flt.Limit-1].TriggeredAt, ID: page[flt.Limit-1].ID}
	}
	return page, next, nil
}

// UpdateAlert emulates the A4 transitions and the audit record.
func (f *fakeRepo) UpdateAlert(ctx context.Context, p *authmiddleware.Principal, alertID, status string) (*Alert, error) {
	f.calls.Add(1)
	if f.err != nil {
		return nil, f.err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, fa := range f.alerts {
		if fa.alert.ID != alertID || fa.tenant != p.TenantID {
			continue
		}
		if fa.alert.Status == "resolved" {
			return nil, ErrAlertResolved
		}
		if fa.alert.Status != status {
			before := statusAudit(fa.alert.Status, fa.alert.ResolvedAt)
			fa.alert.Status = status
			if status == "resolved" {
				now := time.Now().UTC()
				fa.alert.ResolvedAt = &now
			}
			action := "alert.acknowledged"
			if status == "resolved" {
				action = "alert.resolved"
			}
			if err := f.recordAlert(ctx, p, action, alertID, before, statusAudit(fa.alert.Status, fa.alert.ResolvedAt)); err != nil {
				return nil, err
			}
		}
		a := fa.alert
		return &a, nil
	}
	return nil, ErrAlertNotFound
}

func (f *fakeRepo) recordAlert(ctx context.Context, p *authmiddleware.Principal, action, id string, before, after any) error {
	e := audit.Event{Action: action, ResourceType: "alert", ResourceID: id, Summary: action}
	e.Before, _ = json.Marshal(before)
	e.After, _ = json.Marshal(after)
	_, err := f.audit.Record(ctx, nil, audit.Principal{TenantID: p.TenantID, Subject: p.Subject, AuthMethod: p.AuthMethod}, e)
	return err
}

var alertSeq int

func (e *apiEnv) seedAlert(tenant, version, status, severity string, at time.Time) Alert {
	alertSeq++
	model := modelA
	if version == versionB {
		model = modelB
	}
	v, th, cmp := 0.31, 0.2, "gt"
	a := Alert{ID: newUUIDStatic(alertSeq), AlertRuleID: "dddddddd-dddd-4ddd-8ddd-dddddddddddd", TriggeredAt: at.UTC(), Severity: severity, Status: status,
		ModelID: model, ModelVersionID: version, FeatureName: "age", MetricType: "psi", ThresholdAtTrigger: &th, ComparisonAtTrigger: &cmp,
		LastObservedValue: &v, BreachCount: 1, FirstWindowStart: &at, LastWindowStart: &at}
	e.repo.alerts = append(e.repo.alerts, &fakeAlert{tenant: tenant, alert: a})
	return a
}

func newUUIDStatic(n int) string {
	s := strings.Repeat("0", 12) + strconv.Itoa(n)
	return "e0000000-0000-4000-8000-" + s[len(s)-12:]
}

func alertsPath(q url.Values) string {
	if len(q) == 0 {
		return "/v1/alerts"
	}
	return "/v1/alerts?" + q.Encode()
}

func decodeAlerts(t *testing.T, body string) AlertList {
	t.Helper()
	var l AlertList
	if err := json.Unmarshal([]byte(body), &l); err != nil {
		t.Fatalf("decode: %v: %s", err, body)
	}
	return l
}

func TestR33_ListNewestFirstPagedAndOnlyOwnTenant(t *testing.T) {
	e := newAPI(t)
	base := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	var ids []string
	for i := 0; i < 5; i++ {
		ids = append(ids, e.seedAlert(tenantA, versionA, "new", "warning", base.Add(time.Duration(i)*time.Minute)).ID)
	}
	e.seedAlert(tenantB, versionB, "new", "critical", base.Add(time.Hour))
	tok := e.iss.token(t, tenantA, "viewer")
	var seen []string
	cursor := ""
	for pages := 0; pages < 5; pages++ {
		q := url.Values{"limit": {"2"}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		r := e.do(t, http.MethodGet, alertsPath(q), tok, nil)
		if r.code != http.StatusOK {
			t.Fatalf("list: %d %s", r.code, r.body)
		}
		l := decodeAlerts(t, r.body)
		for _, a := range l.Alerts {
			if a.ModelVersionID != versionA || a.FeatureName != "age" || a.MetricType != "psi" || a.ThresholdAtTrigger == nil || a.BreachCount != 1 {
				t.Fatalf("alert context: %+v", a)
			}
			seen = append(seen, a.ID)
		}
		if l.NextCursor == "" {
			break
		}
		cursor = l.NextCursor
	}
	if len(seen) != 5 {
		t.Fatalf("listed %d alerts, want tenant A's 5: %v", len(seen), seen)
	}
	for i := range seen {
		if seen[i] != ids[4-i] {
			t.Fatalf("order %v, want newest first of %v", seen, ids)
		}
	}
	if r := e.do(t, http.MethodGet, alertsPath(nil), tok, nil); !strings.Contains(r.body, `"resolved_at":null`) || strings.Contains(r.body, "tenant_id") {
		t.Fatalf("body shape: %s", r.body)
	}
}

func TestR33_ListFilters(t *testing.T) {
	e := newAPI(t)
	base := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	e.seedAlert(tenantA, versionA, "new", "warning", base)
	crit := e.seedAlert(tenantA, versionA, "acknowledged", "critical", base.Add(time.Hour))
	e.seedAlert(tenantA, versionA, "resolved", "warning", base.Add(2*time.Hour))
	tok := e.iss.token(t, tenantA, "owner")
	count := func(q url.Values) int {
		r := e.do(t, http.MethodGet, alertsPath(q), tok, nil)
		if r.code != http.StatusOK {
			t.Fatalf("%v: %d %s", q, r.code, r.body)
		}
		return len(decodeAlerts(t, r.body).Alerts)
	}
	if n := count(url.Values{"severity": {"critical"}}); n != 1 {
		t.Fatalf("severity: %d", n)
	}
	if n := count(url.Values{"status": {"resolved"}}); n != 1 {
		t.Fatalf("status: %d", n)
	}
	if n := count(url.Values{"model_version_id": {versionA}, "model_id": {modelA}}); n != 3 {
		t.Fatalf("version and model: %d", n)
	}
	if n := count(url.Values{"model_id": {modelB}}); n != 0 {
		t.Fatalf("other model: %d", n)
	}
	from, to := crit.TriggeredAt.Format(time.RFC3339), crit.TriggeredAt.Add(time.Minute).Format(time.RFC3339)
	if n := count(url.Values{"from": {from}, "to": {to}}); n != 1 {
		t.Fatalf("from/to: %d", n)
	}
}

func TestR33_ListValidation(t *testing.T) {
	e := newAPI(t)
	tok := e.iss.token(t, tenantA, "owner")
	for _, c := range []struct{ q, field string }{
		{"limit=0", "limit"}, {"limit=101", "limit"}, {"limit=x", "limit"}, {"limit=1&limit=2", "limit"},
		{"cursor=%25", "cursor"}, {"cursor=bm8", "cursor"}, {"severity=info", "severity"}, {"status=open", "status"},
		{"model_id=x", "model_id"}, {"model_version_id=x", "model_version_id"}, {"from=yesterday", "from"},
		{"from=2026-12-20T10:00:00Z&to=2026-12-20T10:00:00Z", "to"}, {"status=new&status=resolved", "status"},
	} {
		r := e.do(t, http.MethodGet, "/v1/alerts?"+c.q, tok, nil)
		if r.code != http.StatusBadRequest || !strings.Contains(r.body, `"field":"`+c.field+`"`) {
			t.Fatalf("%s: %d %s", c.q, r.code, r.body)
		}
	}
	if e.repo.calls.Load() != 0 {
		t.Fatalf("invalid queries reached the repository %d times", e.repo.calls.Load())
	}
}

func TestR33_UpdateTransitionsAndAudit(t *testing.T) {
	e := newAPI(t)
	a := e.seedAlert(tenantA, versionA, "new", "warning", time.Now().Add(-time.Hour))
	tok := e.iss.token(t, tenantA, "ml_engineer")
	path := "/v1/alerts/" + a.ID
	r := e.do(t, http.MethodPatch, path, tok, map[string]string{"status": "acknowledged"})
	if r.code != http.StatusOK || !strings.Contains(r.body, `"status":"acknowledged"`) {
		t.Fatalf("acknowledge: %d %s", r.code, r.body)
	}
	if r := e.do(t, http.MethodPatch, path, tok, map[string]string{"status": "acknowledged"}); r.code != http.StatusOK {
		t.Fatalf("acknowledge again: %d %s", r.code, r.body)
	}
	r = e.do(t, http.MethodPatch, path, tok, map[string]string{"status": "resolved"})
	var got Alert
	_ = json.Unmarshal([]byte(r.body), &got)
	if r.code != http.StatusOK || got.Status != "resolved" || got.ResolvedAt == nil {
		t.Fatalf("resolve: %d %s", r.code, r.body)
	}
	for _, s := range []string{"acknowledged", "resolved"} {
		if r := e.do(t, http.MethodPatch, path, tok, map[string]string{"status": s}); r.code != http.StatusConflict || !strings.Contains(r.body, msgAlertResolved) {
			t.Fatalf("%s after resolve: %d %s", s, r.code, r.body)
		}
	}
	calls := e.audit.Calls()
	if len(calls) != 2 || calls[0].Event.Action != "alert.acknowledged" || calls[1].Event.Action != "alert.resolved" {
		t.Fatalf("audit calls: %+v", calls)
	}
	for _, c := range calls {
		if c.Event.ResourceType != "alert" || c.Event.ResourceID != a.ID || c.Principal.TenantID != tenantA || c.Principal.AuthMethod != "oidc" {
			t.Fatalf("audit event: %+v", c)
		}
	}
	if !strings.Contains(string(calls[1].Event.Before), `"status":"acknowledged"`) || !strings.Contains(string(calls[1].Event.After), `"status":"resolved"`) {
		t.Fatalf("resolve audit payload: %s → %s", calls[1].Event.Before, calls[1].Event.After)
	}
}

func TestR33_UpdateRefusals(t *testing.T) {
	e := newAPI(t)
	a := e.seedAlert(tenantA, versionA, "new", "warning", time.Now())
	tok := e.iss.token(t, tenantA, "owner")
	for _, body := range []interface{}{
		map[string]string{"status": "new"}, map[string]string{"status": "escalated"}, map[string]string{}, `{"status":"resolved","x":1}`,
		`[]`, `{"status":true}`, "",
	} {
		if r := e.do(t, http.MethodPatch, "/v1/alerts/"+a.ID, tok, body); r.code != http.StatusBadRequest {
			t.Fatalf("body %v: %d %s", body, r.code, r.body)
		}
	}
	if r := e.do(t, http.MethodPatch, "/v1/alerts/not-a-uuid", tok, map[string]string{"status": "resolved"}); r.code != http.StatusBadRequest {
		t.Fatalf("bad id: %d", r.code)
	}
	other := e.iss.token(t, tenantB, "owner")
	r1 := e.do(t, http.MethodPatch, "/v1/alerts/"+a.ID, other, map[string]string{"status": "resolved"})
	r2 := e.do(t, http.MethodPatch, "/v1/alerts/"+newUUIDStatic(999), tok, map[string]string{"status": "resolved"})
	if r1.code != http.StatusNotFound || r2.code != http.StatusNotFound || r1.body != r2.body {
		t.Fatalf("not found: %d %s / %d %s (want one 404 body)", r1.code, r1.body, r2.code, r2.body)
	}
	if len(e.audit.Calls()) != 0 {
		t.Fatal("a refused change was audited")
	}
}

func TestR33_RBAC(t *testing.T) {
	for _, c := range []struct {
		role       string
		list, edit int
	}{
		{"owner", 200, 200}, {"admin", 200, 200}, {"ml_engineer", 200, 200}, {"viewer", 200, 403}, {"billing_admin", 403, 403},
	} {
		e := newAPI(t)
		a := e.seedAlert(tenantA, versionA, "new", "warning", time.Now())
		tok := e.iss.token(t, tenantA, c.role)
		if r := e.do(t, http.MethodGet, alertsPath(nil), tok, nil); r.code != c.list {
			t.Fatalf("%s list: %d", c.role, r.code)
		}
		if r := e.do(t, http.MethodPatch, "/v1/alerts/"+a.ID, tok, map[string]string{"status": "acknowledged"}); r.code != c.edit {
			t.Fatalf("%s acknowledge: %d", c.role, r.code)
		}
	}
	e := newAPI(t)
	if r := e.do(t, http.MethodGet, alertsPath(nil), "", nil); r.code != http.StatusUnauthorized {
		t.Fatalf("no credential: %d", r.code)
	}
}

func TestR33_AlertCursorRoundTrip(t *testing.T) {
	in := alertCursor{TriggeredAt: time.Date(2026, 12, 21, 9, 8, 7, 654321000, time.UTC), ID: versionA}
	out, ok := decodeAlertCursor(in.encode())
	if !ok || !out.TriggeredAt.Equal(in.TriggeredAt) || out.ID != in.ID {
		t.Fatalf("round trip: %+v %v", out, ok)
	}
}
