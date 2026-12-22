package audit

// Task 35 (ADR-0025): tenant.updated and the three API-key actions. Their
// payloads never carry a key, a hash or any credential-like text; the generic
// AUD-02 tests in redaction_test.go also cover them through validEvents().

import (
	"strings"
	"testing"
)

const keyID = "f0f0f0f0-f0f0-4f0f-8f0f-f0f0f0f0f0f0"

func TestAUD02_Task35ActionsAccepted(t *testing.T) {
	for _, name := range []string{"tenant.updated", "api_key.created", "api_key.rotated", "api_key.revoked"} {
		expectAccepted(t, name, validEvents()[name])
	}
}

func TestAUD02_Task35ActionsRejectKeysAndUnknownFields(t *testing.T) {
	for _, extra := range []string{`"key":"abc"`, `"hashed_key":"x"`, `"api_key":"x"`, `"tenant_id":"` + tenantA + `"`, `"tier":"free"`, `"status":"active"`} {
		e := validEvents()["api_key.created"]
		e.After = []byte(strings.Replace(string(e.After), "{", "{"+extra+",", 1))
		expectRejected(t, "created+"+extra, e)
		u := validEvents()["tenant.updated"]
		u.After = []byte(strings.Replace(string(u.After), "{", "{"+extra+",", 1))
		u.Before = []byte(strings.Replace(string(u.Before), "{", "{"+extra+",", 1))
		expectRejected(t, "tenant+"+extra, u)
	}
	e := validEvents()["api_key.created"]
	e.After = []byte(strings.Replace(string(e.After), `"ingest query:read"`, `"Bearer abcdefghijklmnopqrstuvwxyz0123"`, 1))
	expectRejected(t, "scopes holding a credential", e)
	r := validEvents()["api_key.revoked"]
	r.After = nil
	expectRejected(t, "revoked without after", r)
	c := validEvents()["api_key.created"]
	c.ResourceID = userID
	expectRejected(t, "created id mismatch", c)
}
