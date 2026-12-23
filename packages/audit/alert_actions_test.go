package audit

// Task 19 (ADR-0008): the Alert Engine's audited actions alert.created and
// alert.reminder_issued. Their payloads carry no tenant-defined text; the
// generic AUD-02 tests in redaction_test.go also cover both actions
// through validEvents().

import (
	"context"
	"errors"
	"strings"
	"testing"
)

const alertID = "c0c0c0c0-c0c0-4c0c-8c0c-c0c0c0c0c0c0"

func alertCreated() Event        { return validEvents()["alert.created"] }
func alertReminder() Event       { return validEvents()["alert.reminder_issued"] }
func enginePrincipal() Principal { return NewSystemPrincipal(tenantA, "alert-engine") }

func recordAs(p Principal, e Event) (*fakeTx, error) {
	tx := &fakeTx{tenant: tenantA}
	_, err := NewRecorder().Record(context.Background(), tx, p, e)
	return tx, err
}

func TestAlertActions_AcceptedFromTheEngineSystemPrincipal(t *testing.T) {
	for name, e := range map[string]Event{"created": alertCreated(), "reminder": alertReminder(),
		"escalated": validEvents()["alert.escalated"]} {
		tx, err := recordAs(enginePrincipal(), e)
		if err != nil {
			t.Fatalf("%s rejected: %v", name, err)
		}
		if tx.execs != 1 {
			t.Fatalf("%s: %d inserts", name, tx.execs)
		}
		// The outbox row carries actor type "system" and the engine subject.
		if tx.args[5] != "alert-engine" || tx.args[6] != "system" || tx.args[3] != "alert" {
			t.Fatalf("%s: outbox args %v", name, tx.args[3:7])
		}
	}
}

func TestAlertActions_TenantTextAndUnknownFieldsRejected(t *testing.T) {
	for _, extra := range []string{`"feature_name":"age"`, `"metric_type":"psi"`, `"tenant_id":"` + tenantA + `"`,
		`"last_observed_value":1`, `"breach_count":2`, `"Status":"new"`} {
		e := alertCreated()
		e.After = []byte(strings.Replace(string(e.After), "{", "{"+extra+",", 1))
		expectRejected(t, "created+"+extra, e)
	}
	r := alertReminder()
	r.After = []byte(`{"suppressed_until":"2026-10-07T14:10:00Z","last_notified_at":"2026-10-07T13:10:00Z","observed_value":0.5}`)
	expectRejected(t, "reminder+observed_value", r)
}

func TestAlertActions_ShapeRules(t *testing.T) {
	cases := map[string]func(e *Event){
		"created with before":       func(e *Event) { e.Before = []byte(`{"status":"new"}`) },
		"created id mismatch":       func(e *Event) { e.ResourceID = ruleID },
		"created malformed rule id": func(e *Event) { e.After = []byte(strings.Replace(string(e.After), ruleID, "not-a-uuid", 1)) },
		"created threshold string": func(e *Event) {
			e.After = []byte(strings.Replace(string(e.After), `"threshold_at_trigger":0.2`, `"threshold_at_trigger":"0.2"`, 1))
		},
		"created null severity": func(e *Event) {
			e.After = []byte(strings.Replace(string(e.After), `"severity":"warning"`, `"severity":null`, 1))
		},
		"created credential text": func(e *Event) {
			e.After = []byte(strings.Replace(string(e.After), `"status":"new"`, `"status":"password=hunter2"`, 1))
		},
		"created wrong resource": func(e *Event) { e.ResourceType = "alert_rule" },
	}
	for name, mod := range cases {
		e := alertCreated()
		mod(&e)
		expectRejected(t, name, e)
	}
	for name, mod := range map[string]func(e *Event){
		"reminder without before": func(e *Event) { e.Before = nil },
		"reminder without after":  func(e *Event) { e.After = nil },
	} {
		e := alertReminder()
		mod(&e)
		expectRejected(t, name, e)
	}
}

func TestAlertActions_TenantMismatchRefused(t *testing.T) {
	_, err := recordAs(NewSystemPrincipal("bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "alert-engine"), alertCreated())
	if !errors.Is(err, ErrTenantMismatch) {
		t.Fatalf("err = %v, want ErrTenantMismatch", err)
	}
	if _, err := recordAs(Principal{TenantID: tenantA, Subject: "alert-engine", AuthMethod: "system"}, alertCreated()); !errors.Is(err, ErrInvalidEvent) {
		t.Fatalf("hand-built system principal: err = %v, want ErrInvalidEvent", err)
	}
	if alertID != "c0c0c0c0-c0c0-4c0c-8c0c-c0c0c0c0c0c0" {
		t.Fatal("fixture id drifted")
	}
}
