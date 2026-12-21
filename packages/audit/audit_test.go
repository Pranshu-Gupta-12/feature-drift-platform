package audit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// fakeTx is a pgx.Tx that answers the tenant lookup and records Exec
// calls. Any other method panics (nil embedded interface).
type fakeTx struct {
	pgx.Tx
	tenant  string
	queries int
	execs   int
	args    []any
	execErr error
}

type fakeRow struct{ v string }

func (r fakeRow) Scan(dest ...any) error { *(dest[0].(*string)) = r.v; return nil }

func (f *fakeTx) QueryRow(context.Context, string, ...any) pgx.Row {
	f.queries++
	return fakeRow{f.tenant}
}

func (f *fakeTx) Exec(_ context.Context, _ string, args ...any) (pgconn.CommandTag, error) {
	f.execs++
	f.args = args
	return pgconn.NewCommandTag("INSERT 0 1"), f.execErr
}

const (
	tenantA = "11111111-1111-4111-8111-111111111111"
	modelID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	ruleID  = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
)

func okPrincipal() Principal {
	return Principal{TenantID: tenantA, Subject: "user-1", AuthMethod: "oidc"}
}

func okEvent() Event {
	return Event{Action: "model.created", ResourceType: "model", ResourceID: modelID, Summary: "Model created", After: []byte(`{"id":"` + modelID + `","name":"x"}`)}
}

// ruleEvent is a valid alert_rule event of the given verb.
func ruleEvent(verb string) Event {
	full := []byte(`{"id":"` + ruleID + `","model_version_id":"` + modelID + `","feature_name":"age","metric_type":"psi","threshold":0.2,"comparison":"gt","suppression_window":null,"enabled":true}`)
	e := Event{Action: "alert_rule." + verb, ResourceType: "alert_rule", ResourceID: ruleID, Summary: "Alert rule " + verb}
	switch verb {
	case "created":
		e.After = full
	case "deleted":
		e.Before = full
	default:
		e.Before, e.After = []byte(`{"threshold":0.2}`), []byte(`{"threshold":0.4}`)
	}
	return e
}

// AUD-01: every invalid input is rejected with ErrInvalidEvent before any SQL.
func TestRecord_ValidationBeforeSQL(t *testing.T) {
	big := []byte(`{"v":"` + strings.Repeat("a", MaxPayloadBytes) + `"}`)
	cases := map[string]func(*Principal, *Event){
		"action format":       func(_ *Principal, e *Event) { e.Action = "Model.Created" },
		"action no verb":      func(_ *Principal, e *Event) { e.Action = "model" },
		"action too long":     func(_ *Principal, e *Event) { e.Action = "a." + strings.Repeat("b", 70) },
		"resource format":     func(_ *Principal, e *Event) { e.ResourceType = "Model-X" },
		"resource id empty":   func(_ *Principal, e *Event) { e.ResourceID = "" },
		"resource id long":    func(_ *Principal, e *Event) { e.ResourceID = strings.Repeat("r", 129) },
		"summary empty":       func(_ *Principal, e *Event) { e.Summary = "" },
		"summary oversize":    func(_ *Principal, e *Event) { e.Summary = strings.Repeat("s", MaxSummaryBytes+1) },
		"summary bad utf8":    func(_ *Principal, e *Event) { e.Summary = "ab\xffcd" },
		"summary NUL":         func(_ *Principal, e *Event) { e.Summary = "a\x00b" },
		"payload oversize":    func(_ *Principal, e *Event) { e.After = big },
		"payload bad utf8":    func(_ *Principal, e *Event) { e.After = []byte("{\"name\":\"ab\xffcd\"}") },
		"payload not object":  func(_ *Principal, e *Event) { e.After = []byte(`[1,2]`) },
		"payload not json":    func(_ *Principal, e *Event) { e.After = []byte(`{"a":`) },
		"payload trailing":    func(_ *Principal, e *Event) { e.After = []byte(`{"a":1}]`) },
		"created with before": func(_ *Principal, e *Event) { e.Before = []byte(`{"name":"x"}`) },
		"created no after":    func(_ *Principal, e *Event) { e.After = nil },
		"updated no before":   func(_ *Principal, e *Event) { *e = ruleEvent("updated"); e.Before = nil },
		"updated no after":    func(_ *Principal, e *Event) { *e = ruleEvent("updated"); e.After = nil },
		"deleted with after": func(_ *Principal, e *Event) {
			*e = ruleEvent("deleted")
			e.After = []byte(`{"enabled":true}`)
		},
		"deleted no before":    func(_ *Principal, e *Event) { *e = ruleEvent("deleted"); e.Before = nil },
		"unregistered verb":    func(_ *Principal, e *Event) { e.Action = "model.deleted" },
		"unregistered type":    func(_ *Principal, e *Event) { e.ResourceType, e.Action = "user", "user.created" },
		"action of other type": func(_ *Principal, e *Event) { e.Action = "alert_rule.created" },
		"tenant not uuid":      func(p *Principal, _ *Event) { p.TenantID = "not-a-uuid" },
		"subject empty":        func(p *Principal, _ *Event) { p.Subject = "" },
		"subject oversize":     func(p *Principal, _ *Event) { p.Subject = strings.Repeat("u", MaxSubjectBytes+1) },
		"unknown auth method":  func(p *Principal, _ *Event) { p.AuthMethod = "basic" },
		"forged system method": func(p *Principal, _ *Event) { p.AuthMethod = "system" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			p, e := okPrincipal(), okEvent()
			mutate(&p, &e)
			tx := &fakeTx{tenant: tenantA}
			_, err := NewRecorder().Record(context.Background(), tx, p, e)
			if !errors.Is(err, ErrInvalidEvent) {
				t.Fatalf("err = %v, want ErrInvalidEvent", err)
			}
			if tx.queries != 0 || tx.execs != 0 {
				t.Fatalf("SQL issued before validation: queries=%d execs=%d", tx.queries, tx.execs)
			}
		})
	}
}

// AUD-03: the same logical payload in different key orders and spacing
// yields identical canonical bytes and digest; numbers keep their text.
func TestRecord_CanonicalPayload(t *testing.T) {
	var got [][]any
	for _, body := range []string{
		`{"status":"active","feature_schema":{"b":"number","a":{"y":1,"x":0.10}},"id":"` + modelID + `","version_label":"<&>"}`,
		"{ \"version_label\" : \"<&>\", \"id\":\"" + modelID + "\",\"feature_schema\":{\"a\":{\"x\":0.10,\"y\":1},\"b\":\"number\"},\"status\":\"active\"}",
	} {
		tx := &fakeTx{tenant: tenantA}
		e := Event{Action: "model_version.created", ResourceType: "model_version", ResourceID: modelID, Summary: "Model version created", After: []byte(body)}
		if _, err := NewRecorder().Record(context.Background(), tx, okPrincipal(), e); err != nil {
			t.Fatal(err)
		}
		got = append(got, tx.args)
	}
	p0, p1 := got[0][8].([]byte), got[1][8].([]byte)
	if string(p0) != string(p1) || got[0][9] != got[1][9] {
		t.Fatalf("not canonical: %s vs %s", p0, p1)
	}
	want := `{"after":{"feature_schema":{"a":{"x":0.10,"y":1},"b":"number"},"id":"` + modelID + `","status":"active","version_label":"<&>"}}`
	if string(p0) != want {
		t.Fatalf("canonical bytes = %s", p0)
	}
	sum := sha256.Sum256(p0)
	if got[0][9] != hex.EncodeToString(sum[:]) {
		t.Fatal("digest does not match payload bytes")
	}
}

func TestRecord_InsertArgumentsAndActorTypes(t *testing.T) {
	uuidRe := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	for method, want := range map[string]string{"oidc": "oidc", "api_key": "api_key"} {
		tx := &fakeTx{tenant: strings.ToUpper(tenantA)}
		p := okPrincipal()
		p.AuthMethod = method
		ctx := WithTraceID(context.Background(), "trace-123")
		id, err := NewRecorder().Record(ctx, tx, p, okEvent())
		if err != nil {
			t.Fatal(err)
		}
		if !uuidRe.MatchString(id) || tx.args[0] != id {
			t.Fatalf("event id %q / arg %v", id, tx.args[0])
		}
		if tx.args[1] != tenantA || tx.args[5] != "user-1" || tx.args[6] != want || tx.args[10] != "trace-123" {
			t.Fatalf("args = %v", tx.args)
		}
	}
	tx := &fakeTx{tenant: tenantA}
	if _, err := NewRecorder().Record(context.Background(), tx, NewSystemPrincipal(tenantA, "retention-job"), okEvent()); err != nil || tx.args[6] != "system" {
		t.Fatalf("system principal: %v %v", err, tx.args)
	}
	// Invalid trace ids are dropped, not stored.
	tx = &fakeTx{tenant: tenantA}
	if _, err := NewRecorder().Record(WithTraceID(context.Background(), "bad trace\n"), tx, okPrincipal(), okEvent()); err != nil || tx.args[10] != "" {
		t.Fatalf("invalid trace id kept: %v %v", err, tx.args[10])
	}
}

// AUD-04 (unit half): tenant mismatch or unset tenant context → no insert.
func TestRecord_TenantMismatch(t *testing.T) {
	for _, ctxTenant := range []string{"", "22222222-2222-4222-8222-222222222222"} {
		tx := &fakeTx{tenant: ctxTenant}
		_, err := NewRecorder().Record(context.Background(), tx, okPrincipal(), okEvent())
		if !errors.Is(err, ErrTenantMismatch) || tx.execs != 0 {
			t.Fatalf("tenant %q: err=%v execs=%d", ctxTenant, err, tx.execs)
		}
	}
}

func TestRecord_WriteErrorWrapped(t *testing.T) {
	tx := &fakeTx{tenant: tenantA, execErr: errors.New("boom")}
	if _, err := NewRecorder().Record(context.Background(), tx, okPrincipal(), okEvent()); !errors.Is(err, ErrWrite) {
		t.Fatalf("err = %v", err)
	}
	if _, err := NewRecorder().Record(context.Background(), nil, okPrincipal(), okEvent()); !errors.Is(err, ErrInvalidEvent) {
		t.Fatalf("nil tx: %v", err)
	}
}
