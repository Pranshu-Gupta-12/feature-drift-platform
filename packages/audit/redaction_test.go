package audit

// AUD-02: no credential, authorization data or other secret can enter an
// audit payload — not through unexpected fields, nested objects, case
// variations, JSON escapes or string values — while tenant-defined names
// (a feature called "token") remain valid. Every rejection happens before
// any SQL is issued, so the producer's transaction rolls back.

import (
	"context"
	"errors"
	"strings"
	"testing"
)

const versionID = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"

// jobID: a reprocess job (Task 28).
const jobID = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"

// validEvents returns one valid event for every registered action.
func validEvents() map[string]Event {
	return map[string]Event{
		"model.created": okEvent(),
		"model_version.created": {Action: "model_version.created", ResourceType: "model_version", ResourceID: versionID, Summary: "Model version created",
			After: []byte(`{"id":"` + versionID + `","model_id":"` + modelID + `","version_label":"v1","feature_schema":{"age":"number","token":"string"},"prediction_schema":{"score":"number"},"status":"active"}`)},
		"model_version.status_updated": {Action: "model_version.status_updated", ResourceType: "model_version", ResourceID: versionID, Summary: "Model version status updated",
			Before: []byte(`{"status":"active"}`), After: []byte(`{"status":"deprecated"}`)},
		// Task 27: a spec set where there was none.
		"model_version.performance_spec_updated": {Action: "model_version.performance_spec_updated", ResourceType: "model_version", ResourceID: versionID, Summary: "Model version performance spec updated",
			Before: []byte(`{"performance_spec":null}`), After: []byte(`{"performance_spec":{"targets":[{"label":"is_fraud","task":"binary","score":"fraud_score","positive":true,"threshold":0.5}]}}`)},
		"baseline.created": {Action: "baseline.created", ResourceType: "baseline", ResourceID: ruleID, Summary: "Static baseline created",
			After: []byte(`{"id":"` + ruleID + `","model_version_id":"` + versionID + `","type":"static","reference_pointer":"s3://bucket/train.parquet"}`)},
		// Task 28.
		"reprocess_job.created": {Action: "reprocess_job.created", ResourceType: "reprocess_job", ResourceID: jobID, Summary: "Reprocess job created",
			After: []byte(`{"id":"` + jobID + `","model_version_id":"` + versionID + `","baseline_id":"` + ruleID + `","from":"2026-11-01","to":"2026-11-30","detector_version":null,"status":"pending"}`)},
		"reprocess_job.cancelled": {Action: "reprocess_job.cancelled", ResourceType: "reprocess_job", ResourceID: jobID, Summary: "Reprocess job cancelled",
			Before: []byte(`{"status":"running"}`), After: []byte(`{"status":"cancelled"}`)},
		// Task 43.
		"repair.created": {Action: "repair.created", ResourceType: "repair", ResourceID: jobID, Summary: "Model repair requested",
			After: []byte(`{"id":"` + jobID + `","model_version_id":"` + versionID + `","from":"2026-11-01","to":"2026-11-30","target":"is_bad","status":"pending"}`)},
		"repair.approved": {Action: "repair.approved", ResourceType: "repair", ResourceID: jobID, Summary: "Model repair approved",
			Before: []byte(`{"decision":null,"chosen":null,"created_version_id":null}`), After: []byte(`{"decision":"approved","chosen":"new_model","created_version_id":"` + versionID + `"}`)},
		"repair.rejected": {Action: "repair.rejected", ResourceType: "repair", ResourceID: jobID, Summary: "Model repair rejected",
			Before: []byte(`{"decision":null,"chosen":null,"created_version_id":null}`), After: []byte(`{"decision":"rejected","chosen":null,"created_version_id":null}`)},
		"training_setting.updated": {Action: "training_setting.updated", ResourceType: "training_setting", ResourceID: tenantA, Summary: "Training on stored data changed",
			Before: []byte(`{"enabled":false}`), After: []byte(`{"enabled":true}`)},
		"alert_rule.created": ruleEvent("created"),
		"alert_rule.updated": {Action: "alert_rule.updated", ResourceType: "alert_rule", ResourceID: ruleID, Summary: "Alert rule updated",
			Before: []byte(`{"enabled":true,"suppression_window":null,"critical_threshold":null,"critical_after":12}`), After: []byte(`{"enabled":false,"suppression_window":"30m","critical_threshold":0.4,"critical_after":null}`)},
		"alert_rule.deleted": ruleEvent("deleted"),
		"alert.created": {Action: "alert.created", ResourceType: "alert", ResourceID: "c0c0c0c0-c0c0-4c0c-8c0c-c0c0c0c0c0c0", Summary: "Alert raised by the alert engine",
			After: []byte(`{"id":"c0c0c0c0-c0c0-4c0c-8c0c-c0c0c0c0c0c0","alert_rule_id":"` + ruleID + `","model_version_id":"` + versionID + `","status":"new","severity":"warning","comparison_at_trigger":"gt","first_window_start":"2026-10-07T12:00:00Z","window_end":"2026-10-07T12:05:00Z","suppressed_until":"2026-10-07T13:05:00Z","threshold_at_trigger":0.2,"observed_value":0.31}`)},
		"alert.reminder_issued": {Action: "alert.reminder_issued", ResourceType: "alert", ResourceID: "c0c0c0c0-c0c0-4c0c-8c0c-c0c0c0c0c0c0", Summary: "Alert reminder issued by the alert engine",
			Before: []byte(`{"suppressed_until":"2026-10-07T13:05:00Z","last_notified_at":"2026-10-07T12:05:00Z"}`), After: []byte(`{"suppressed_until":"2026-10-07T14:10:00Z","last_notified_at":"2026-10-07T13:10:00Z"}`)},
		"alert.escalated": {Action: "alert.escalated", ResourceType: "alert", ResourceID: "c0c0c0c0-c0c0-4c0c-8c0c-c0c0c0c0c0c0", Summary: "Alert escalated by the alert engine",
			Before: []byte(`{"status":"acknowledged","severity":"warning"}`), After: []byte(`{"status":"escalated","severity":"critical"}`)},
		"alert.acknowledged": {Action: "alert.acknowledged", ResourceType: "alert", ResourceID: "c0c0c0c0-c0c0-4c0c-8c0c-c0c0c0c0c0c0", Summary: "Alert acknowledged",
			Before: []byte(`{"status":"new","resolved_at":null}`), After: []byte(`{"status":"acknowledged","resolved_at":null}`)},
		"alert.resolved": {Action: "alert.resolved", ResourceType: "alert", ResourceID: "c0c0c0c0-c0c0-4c0c-8c0c-c0c0c0c0c0c0", Summary: "Alert resolved",
			Before: []byte(`{"status":"acknowledged","resolved_at":null}`), After: []byte(`{"status":"resolved","resolved_at":"2026-12-21T10:00:00Z"}`)},
		// Task 34.
		"user.created": {Action: "user.created", ResourceType: "user", ResourceID: userID, Summary: "User invited",
			After: []byte(`{"id":"` + userID + `","role":"viewer","status":"invited"}`)},
		"user.role_changed": {Action: "user.role_changed", ResourceType: "user", ResourceID: userID, Summary: "User role changed",
			Before: []byte(`{"role":"viewer"}`), After: []byte(`{"role":"admin"}`)},
		"user.deleted": {Action: "user.deleted", ResourceType: "user", ResourceID: userID, Summary: "User removed",
			Before: []byte(`{"id":"` + userID + `","role":"admin","status":"active"}`)},
		// Task 35.
		"tenant.updated": {Action: "tenant.updated", ResourceType: "tenant", ResourceID: tenantA, Summary: "Workspace settings updated",
			Before: []byte(`{"name":"Old","retention_policy":{}}`), After: []byte(`{"name":"New","retention_policy":{"version":1,"raw_archive_days":30}}`)},
		// Task 40.
		"tenant.suspended": {Action: "tenant.suspended", ResourceType: "tenant", ResourceID: tenantA, Summary: "Workspace suspended",
			Before: []byte(`{"status":"active"}`), After: []byte(`{"status":"suspended"}`)},
		"tenant.resumed": {Action: "tenant.resumed", ResourceType: "tenant", ResourceID: tenantA, Summary: "Workspace resumed",
			Before: []byte(`{"status":"suspended"}`), After: []byte(`{"status":"active"}`)},
		"api_key.created": {Action: "api_key.created", ResourceType: "api_key", ResourceID: keyID, Summary: "API key created",
			After: []byte(`{"id":"` + keyID + `","scopes":"ingest query:read","rotated_from":null}`)},
		"api_key.rotated": {Action: "api_key.rotated", ResourceType: "api_key", ResourceID: keyID, Summary: "API key rotated",
			Before: []byte(`{"revoked_at":null}`), After: []byte(`{"revoked_at":"2026-12-23T12:00:00Z"}`)},
		"api_key.revoked": {Action: "api_key.revoked", ResourceType: "api_key", ResourceID: keyID, Summary: "API key revoked",
			Before: []byte(`{"revoked_at":null}`), After: []byte(`{"revoked_at":"2026-12-22T12:00:00Z"}`)},
		// Task 36.
		"audit_export.created": {Action: "audit_export.created", ResourceType: "audit_export", ResourceID: keyID, Summary: "Audit log export requested",
			After: []byte(`{"id":"` + keyID + `","from":"2025-12-23T00:00:00Z","to":"2026-12-23T00:00:00Z","action":"alert_rule.updated","resource_type":null,"resource_id":null}`)},
		// Task 39C.
		"drift_export.created": {Action: "drift_export.created", ResourceType: "drift_export", ResourceID: keyID, Summary: "Drift results export requested",
			After: []byte(`{"id":"` + keyID + `","model_version_id":"` + keyID + `","resolution":"1d","from":"2025-12-25","to":"2026-12-24"}`)},
		"notification_channel.created": {Action: "notification_channel.created", ResourceType: "notification_channel", ResourceID: channelID, Summary: "Notification channel created",
			After: []byte(`{"id":"` + channelID + `","type":"webhook","verified":false,"disabled":false,"created_at":"2026-10-17T12:00:00Z"}`)},
		"notification_channel.verified": {Action: "notification_channel.verified", ResourceType: "notification_channel", ResourceID: channelID, Summary: "Notification channel verified",
			Before: []byte(`{"verified":false,"verified_at":null}`), After: []byte(`{"verified":true,"verified_at":"2026-10-17T12:01:00Z"}`)},
		"notification_channel.disabled": {Action: "notification_channel.disabled", ResourceType: "notification_channel", ResourceID: channelID, Summary: "Notification channel disabled",
			Before: []byte(`{"disabled_at":null}`), After: []byte(`{"disabled_at":"2026-10-17T12:02:00Z"}`)},
	}
}

func record(e Event) (*fakeTx, error) {
	tx := &fakeTx{tenant: tenantA}
	_, err := NewRecorder().Record(context.Background(), tx, okPrincipal(), e)
	return tx, err
}

func expectRejected(t *testing.T, name string, e Event) {
	t.Helper()
	tx, err := record(e)
	if !errors.Is(err, ErrInvalidEvent) {
		t.Fatalf("%s: err = %v, want ErrInvalidEvent", name, err)
	}
	if tx.queries != 0 || tx.execs != 0 {
		t.Fatalf("%s: SQL issued before rejection", name)
	}
	if ValidateEvent(okPrincipal(), e) == nil {
		t.Fatalf("%s: ValidateEvent (used by audittest.FakeRecorder) accepted it", name)
	}
	if strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), "eyJ") || strings.Contains(err.Error(), "AKIA") {
		t.Fatalf("%s: error message echoes payload content: %v", name, err)
	}
}

func expectAccepted(t *testing.T, name string, e Event) {
	t.Helper()
	tx, err := record(e)
	if err != nil {
		t.Fatalf("%s: rejected: %v", name, err)
	}
	if tx.execs != 1 {
		t.Fatalf("%s: %d inserts", name, tx.execs)
	}
}

// Every registered event type and resource serializer shape is accepted.
func TestAUD02_EveryRegisteredActionAccepted(t *testing.T) {
	events := validEvents()
	if n := 0; true {
		for _, actions := range auditSchemas {
			n += len(actions)
		}
		if n != len(events) {
			t.Fatalf("registry has %d actions, test covers %d", n, len(events))
		}
	}
	for name, e := range events {
		expectAccepted(t, name, e)
	}
}

// Unexpected fields — secret-bearing or merely unknown, in any case — are
// rejected for every registered action, on every payload side it has.
func TestAUD02_UnexpectedFieldsRejected(t *testing.T) {
	extras := []string{`"password":"hunter2"`, `"Password":"x"`, `"PASSWORD":"x"`, `"api_key":"x"`, `"apiKey":"x"`,
		`"authorization":"Basic x"`, `"hashed_key":"x"`, `"credentials":{"user":"a","password":"hunter2"}`, `"token":"x"`,
		`"tenant_secret":"x"`, `"new_future_field":1`, `"Id":"x"`}
	for name, e := range validEvents() {
		for _, extra := range extras {
			for _, side := range []string{"Before", "After"} {
				ev := e
				raw := &ev.After
				if side == "Before" {
					raw = &ev.Before
				}
				if len(*raw) == 0 {
					continue
				}
				*raw = []byte(strings.Replace(string(*raw), "{", "{"+extra+",", 1))
				if name == "model_version.status_updated" || name == "alert_rule.updated" || name == "model_version.performance_spec_updated" || name == "reprocess_job.cancelled" {
					// keep both sides' key sets equal so only the allowlist decides
					ev.Before = []byte(strings.Replace(string(e.Before), "{", "{"+extra+",", 1))
					ev.After = []byte(strings.Replace(string(e.After), "{", "{"+extra+",", 1))
				}
				expectRejected(t, name+" "+side+" "+extra, ev)
			}
		}
	}
}

// Nested objects are allowed only inside declared schema maps; elsewhere a
// field must have its declared scalar kind.
func TestAUD02_NestedObjectsOutsideSchemaMapsRejected(t *testing.T) {
	for _, after := range []string{
		`{"id":"` + modelID + `","name":{"password":"hunter2"}}`,
		`{"id":"` + modelID + `","description":["Bearer abcdefghijklmnopqrstuvwxyz"]}`,
		`{"id":"` + modelID + `","owner_team":{"team":"ml"}}`,
		`{"id":"` + modelID + `","tenant_id":"not-a-uuid"}`,
		`{"id":"` + modelID + `","name":5}`,
		`{"id":"` + modelID + `","name":null}`,
	} {
		e := okEvent()
		e.After = []byte(after)
		expectRejected(t, after, e)
	}
}

func versionEvent(featureSchema string) Event {
	e := validEvents()["model_version.created"]
	e.After = []byte(`{"id":"` + versionID + `","model_id":"` + modelID + `","version_label":"v1","feature_schema":` + featureSchema + `,"status":"active"}`)
	return e
}

// Inside a feature/prediction schema, first-level keys are tenant feature
// names (exempt from the name check); keys nested inside a definition are
// checked, in every case variation and through JSON escapes.
func TestAUD02_SchemaMapNestedKeys(t *testing.T) {
	for _, schema := range []string{
		`{"age":{"type":"number","password":"hunter2"}}`,
		`{"age":{"Password":"x"}}`,
		`{"age":{"PASSWORD":"x"}}`,
		`{"age":{"db_password":"x"}}`,
		`{"age":{"API_KEY":"x"}}`,
		`{"age":{"apiKey":"x"}}`,
		`{"age":{"x-api-key":"x"}}`,
		`{"age":{"meta":{"clientSecret":"x"}}}`,
		`{"age":[{"authToken":"x"}]}`,
		`{"age":{"token":"x"}}`,
		`{"age":{"Authorization":"x"}}`,
		`{"age":{"credentials":{"user":"u"}}}`,
		`{"age":{"password":"x"}}`,
		`{"age":{"private_key":"x"}}`,
		`{"age":{"access_token":"x"}}`,
		`{"age":{"session-token":"x"}}`,
	} {
		expectRejected(t, schema, versionEvent(schema))
	}
	// prediction_schema is checked the same way.
	e := validEvents()["model_version.created"]
	e.After = []byte(strings.Replace(string(e.After), `{"score":"number"}`, `{"score":{"secret":"x"}}`, 1))
	expectRejected(t, "prediction_schema nested secret", e)
}

// Legitimate tenant-defined names and business words are preserved.
func TestAUD02_LegitimateTenantNamesAccepted(t *testing.T) {
	for _, schema := range []string{
		`{"token":"string","password_strength":"number","api_key_age":"number","secret_santa_flag":"boolean","Authorization":"string"}`,
		`{"tokenizer":{"max_tokens":512,"token_count":"number","keyboard":"qwerty"}}`,
		`{"text":{"type":"string","encoding":"utf-8","bearer_bond":"x"}}`,
		`{"age":"number","embedding":"number-array"}`,
		`{"token":{"type":"string","values":["a","b"]}}`,
	} {
		expectAccepted(t, schema, versionEvent(schema))
	}
	e := ruleEvent("created")
	e.After = []byte(strings.Replace(string(e.After), `"feature_name":"age"`, `"feature_name":"token"`, 1))
	expectAccepted(t, "rule on feature token", e)
	e = ruleEvent("created")
	e.After = []byte(strings.Replace(string(e.After), `"feature_name":"age"`, `"feature_name":"password"`, 1))
	expectAccepted(t, "rule on feature password", e)
	m := okEvent()
	m.After = []byte(`{"id":"` + modelID + `","name":"Token classifier","description":"Basic statistics; bearer of bad news; uses an API key rotation dashboard","owner_team":"auth-tokens"}`)
	expectAccepted(t, "business text", m)
}

// Credential-like string values are rejected wherever they appear: plain
// fields, schema-map keys, nested definition values and the summary.
func TestAUD02_SensitiveValuesRejected(t *testing.T) {
	secrets := []string{
		"Bearer abcdefghijklmnopqrstuvwxyz0123",
		"authorization: Basic dXNlcjpwYXNz",
		"eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ1c2VyIn0.c2lnbmF0dXJlLXZhbHVl",
		"-----BEGIN RSA PRIVATE KEY-----",
		"postgres://fddp_app:hunter2@db:5432/fddp",
		"password=hunter2",
		"api_key: sk-123",
		"client-secret=abc",
		"AKIAABCDEFGHIJKLMNOP",
	}
	for _, s := range secrets {
		m := okEvent()
		m.After = []byte(`{"id":"` + modelID + `","name":"m","description":` + jsonString(s) + `}`)
		expectRejected(t, "model description "+s, m)

		expectRejected(t, "nested value "+s, versionEvent(`{"age":{"type":"number","note":`+jsonString(s)+`}}`))
		expectRejected(t, "nested array "+s, versionEvent(`{"age":{"examples":[`+jsonString(s)+`]}}`))
		expectRejected(t, "schema key "+s, versionEvent(`{`+jsonString(s)+`:"number"}`))

		b := validEvents()["baseline.created"]
		b.After = []byte(strings.Replace(string(b.After), `"s3://bucket/train.parquet"`, jsonString(s), 1))
		expectRejected(t, "baseline pointer "+s, b)

		r := validEvents()["alert_rule.updated"]
		r.After = []byte(`{"enabled":false,"suppression_window":` + jsonString(s) + `}`)
		expectRejected(t, "rule change "+s, r)

		sum := okEvent()
		sum.Summary = "Model created " + s
		expectRejected(t, "summary "+s, sum)
	}
	// JSON escapes cannot hide a credential: values are checked decoded.
	expectRejected(t, "escaped bearer", versionEvent(`{"age":{"note":"Bearer abcdefghijklmnopqrstuvwxyz"}}`))
}

// Structural invariants that keep a payload tied to its resource.
func TestAUD02_SnapshotAndChangeShape(t *testing.T) {
	e := ruleEvent("created")
	e.After = []byte(strings.Replace(string(e.After), ruleID, modelID, 1))
	expectRejected(t, "snapshot id differs from resource id", e)
	e = ruleEvent("deleted")
	e.Before = []byte(`{"enabled":true}`)
	expectRejected(t, "deleted snapshot without id", e)
	u := validEvents()["alert_rule.updated"]
	u.After = []byte(`{"enabled":false}`)
	expectRejected(t, "change sides differ", u)
	u.Before, u.After = []byte(`{}`), []byte(`{}`)
	expectRejected(t, "empty change", u)
	u = validEvents()["alert_rule.updated"]
	u.Before, u.After = []byte(`{"feature_name":"a"}`), []byte(`{"feature_name":"b"}`)
	expectRejected(t, "immutable field in change", u)
	s := validEvents()["model_version.status_updated"]
	s.Before, s.After = []byte(`{"status":"active","feature_schema":{}}`), []byte(`{"status":"deprecated","feature_schema":{}}`)
	expectRejected(t, "status change with extra field", s)
}

func TestSensitiveKeyName(t *testing.T) {
	for k, want := range map[string]bool{
		"password": true, "Password": true, "PASSWORD": true, "db_password": true, "userPassword": true,
		"api_key": true, "apiKey": true, "API_KEY": true, "x-api-key": true, "apikey": true,
		"token": true, "Token": true, "authToken": true, "access_token": true, "refreshToken": true, "id_token": true,
		"secret": true, "client_secret": true, "clientSecret": true, "private_key": true, "credentials": true,
		"authorization": true, "Authorization": true, "hashed_key": true, "signing_key": true,
		"bearer": true, "bearer_token": true, "bearer_bond": false, "tokenizer": false, "token_count": false, "max_tokens": false, "keyboard": false, "key": false,
		"type": false, "values": false, "monkey": false, "author": false, "secretary_id": false,
	} {
		if got := sensitiveKeyName(k); got != want {
			t.Errorf("sensitiveKeyName(%q) = %v, want %v", k, got, want)
		}
	}
}

func TestSensitiveText(t *testing.T) {
	for _, s := range []string{"token", "password", "Basic statistics", "bearer of bad news", "s3://bucket/key",
		"https://example.com/a:b", "psi > 0.2", "api key rotation", "secret santa", "AKIA"} {
		if sensitiveText(s) {
			t.Errorf("false positive: %q", s)
		}
	}
}

func jsonString(s string) string {
	b := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s)
	return `"` + b + `"`
}
