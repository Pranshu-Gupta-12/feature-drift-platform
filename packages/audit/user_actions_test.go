package audit

// Task 34 (ADR-0024): the RBAC service's audited actions user.created
// (an invite), user.role_changed and user.deleted. Their payloads carry
// identifiers, the role and the status only, never the e-mail address or
// the SSO subject. The generic AUD-02 tests in redaction_test.go also
// cover all three through validEvents().

import (
	"strings"
	"testing"
)

const userID = "e0e0e0e0-e0e0-4e0e-8e0e-e0e0e0e0e0e0"

func TestAUD02_UserActionsAccepted(t *testing.T) {
	for _, name := range []string{"user.created", "user.role_changed", "user.deleted"} {
		expectAccepted(t, name, validEvents()[name])
	}
}

func TestAUD02_UserActionsRejectPersonalData(t *testing.T) {
	for _, extra := range []string{`"email":"a@example.test"`, `"sso_subject":"kc-123"`, `"tenant_id":"` + tenantA + `"`,
		`"password":"x"`, `"last_sign_in_at":"2026-12-21T10:00:00Z"`} {
		for _, name := range []string{"user.created", "user.deleted"} {
			e := validEvents()[name]
			if name == "user.created" {
				e.After = []byte(strings.Replace(string(e.After), "{", "{"+extra+",", 1))
			} else {
				e.Before = []byte(strings.Replace(string(e.Before), "{", "{"+extra+",", 1))
			}
			expectRejected(t, name+"+"+extra, e)
		}
		e := validEvents()["user.role_changed"]
		e.After = []byte(strings.Replace(string(e.After), "{", "{"+extra+",", 1))
		expectRejected(t, "role_changed+"+extra, e)
	}
}

func TestAUD02_UserActionsShape(t *testing.T) {
	cases := map[string]Event{}
	e := validEvents()["user.created"]
	e.Before = []byte(`{"id":"` + userID + `","role":"viewer","status":"invited"}`)
	cases["created with before"] = e
	e = validEvents()["user.created"]
	e.ResourceID = jobID
	cases["created id mismatch"] = e
	e = validEvents()["user.deleted"]
	e.After = []byte(`{"id":"` + userID + `","role":"admin","status":"active"}`)
	cases["deleted with after"] = e
	e = validEvents()["user.role_changed"]
	e.Before = nil
	cases["role change without before"] = e
	e = validEvents()["user.role_changed"]
	e.ResourceType = "alert"
	cases["wrong resource type"] = e
	for name, ev := range cases {
		expectRejected(t, name, ev)
	}
}
