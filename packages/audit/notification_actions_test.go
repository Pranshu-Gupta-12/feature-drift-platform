package audit

// Task 20 (ADR-0009, OD-12): the Notification Service's audited actions
// notification_channel.created, .verified and .disabled. Their payloads
// carry identifiers and status fields only — never configuration, URLs,
// hosts, recipients, secrets, ciphertext, verification codes or hashes, or
// message bodies. The generic AUD-02 tests in redaction_test.go also cover
// all three actions through validEvents().

import (
	"errors"
	"strings"
	"testing"
)

const channelID = "d0d0d0d0-d0d0-4d0d-8d0d-d0d0d0d0d0d0"

func channelEvent(action string) Event { return validEvents()["notification_channel."+action] }

func oidcPrincipal() Principal {
	return Principal{TenantID: tenantA, Subject: "user-owner", AuthMethod: string(ActorOIDC)}
}

func TestNotificationChannelActions_AcceptedFromOIDCPrincipal(t *testing.T) {
	for _, a := range []string{"created", "verified", "disabled"} {
		tx, err := recordAs(oidcPrincipal(), channelEvent(a))
		if err != nil {
			t.Fatalf("%s rejected: %v", a, err)
		}
		if tx.execs != 1 || tx.args[3] != "notification_channel" || tx.args[6] != "oidc" {
			t.Fatalf("%s: execs=%d args %v", a, tx.execs, tx.args[3:7])
		}
	}
}

// NS-17: sensitive and unknown fields are rejected on every side.
func TestNotificationChannelActions_SensitiveFieldsRejected(t *testing.T) {
	extras := []string{
		`"config":{"url":"https://hooks.example.com"}`, `"url":"https://hooks.example.com/x"`, `"url_host":"hooks.example.com"`,
		`"recipient":"ops@example.com"`, `"recipient_masked":"o***@example.com"`, `"signing_secret":"whsec_abc"`,
		`"secret_ciphertext":"AAAA"`, `"secret_key_id":"k1"`, `"verification_code":"ABCDEFGH"`, `"verification_code_hash":"AAAA"`,
		`"code":"ABCDEFGH"`, `"body":"hello"`, `"tenant_id":"` + tenantA + `"`, `"Type":"email"`,
	}
	for _, a := range []string{"created", "verified", "disabled"} {
		for _, extra := range extras {
			e := channelEvent(a)
			e.After = []byte(strings.Replace(string(e.After), "{", "{"+extra+",", 1))
			expectRejected(t, a+" after+"+extra, e)
			if len(e.Before) > 0 {
				e = channelEvent(a)
				e.Before = []byte(strings.Replace(string(e.Before), "{", "{"+extra+",", 1))
				expectRejected(t, a+" before+"+extra, e)
			}
		}
	}
	// Credential-like content in an allowlisted string field.
	e := channelEvent("created")
	e.After = []byte(strings.Replace(string(e.After), `"type":"webhook"`, `"type":"secret=hunter2"`, 1))
	expectRejected(t, "credential text in type", e)
}

func TestNotificationChannelActions_ShapeRules(t *testing.T) {
	for name, c := range map[string]struct {
		action string
		mod    func(e *Event)
	}{
		"created with before": {"created", func(e *Event) { e.Before = []byte(`{"verified":false}`) }},
		"created id mismatch": {"created", func(e *Event) { e.ResourceID = ruleID }},
		"created bool as string": {"created", func(e *Event) {
			e.After = []byte(strings.Replace(string(e.After), `"verified":false`, `"verified":"false"`, 1))
		}},
		"created null type": {"created", func(e *Event) {
			e.After = []byte(strings.Replace(string(e.After), `"type":"webhook"`, `"type":null`, 1))
		}},
		"verified no before":  {"verified", func(e *Event) { e.Before = nil }},
		"verified no after":   {"verified", func(e *Event) { e.After = nil }},
		"disabled no before":  {"disabled", func(e *Event) { e.Before = nil }},
		"wrong resource type": {"disabled", func(e *Event) { e.ResourceType = "alert_rule" }},
		"unregistered verb":   {"disabled", func(e *Event) { e.Action = "notification_channel.deleted" }},
	} {
		e := channelEvent(c.action)
		c.mod(&e)
		expectRejected(t, name, e)
	}
}

func TestNotificationChannelActions_TenantMismatchRefused(t *testing.T) {
	p := oidcPrincipal()
	p.TenantID = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	if _, err := recordAs(p, channelEvent("created")); !errors.Is(err, ErrTenantMismatch) {
		t.Fatalf("err = %v, want ErrTenantMismatch", err)
	}
}
