package audit

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode"
)

// ---------------------------------------------------------------------
// Audit-safe field allowlist (AUD-02)
//
// Every audited (resource type, action) pair is registered here with the
// exact fields its Before/After may carry and the JSON kind of each. An
// event for an unregistered resource or action, or a payload with any
// field outside its allowlist, is rejected — so a new resource field (for
// example a credential added to a resource later) can never flow into an
// audit record by accident. Producers serialize dedicated audit DTOs whose
// fields match these lists.
// ---------------------------------------------------------------------

type fieldKind int

const (
	kindString fieldKind = iota + 1
	kindUUID
	kindNumber
	kindBool
	// kindSchemaMap is a tenant-defined schema object such as a model
	// version's feature_schema: {"<feature name>": <definition>}. Its
	// first-level keys are tenant feature names and are NOT checked against
	// sensitive key names (a feature may legitimately be called "token");
	// keys nested inside a definition are. Every key and string value at
	// every depth is scanned for credential-like content.
	kindSchemaMap
)

type fieldSpec struct {
	kind     fieldKind
	nullable bool
}

// actionSpec describes one audited action.
type actionSpec struct {
	fields map[string]fieldSpec
	// snapshot: the payload side is a full resource and must carry "id"
	// equal to the event's ResourceID (created → After, deleted → Before).
	snapshot bool
}

var (
	uuidField   = fieldSpec{kind: kindUUID}
	stringField = fieldSpec{kind: kindString}

	modelFields = map[string]fieldSpec{
		"id": uuidField, "tenant_id": uuidField, "name": stringField,
		"description": stringField, "owner_team": stringField,
	}
	modelVersionFields = map[string]fieldSpec{
		"id": uuidField, "model_id": uuidField, "version_label": stringField,
		"feature_schema":    {kind: kindSchemaMap},
		"prediction_schema": {kind: kindSchemaMap, nullable: true},
		"status":            stringField,
		// Task 27 (ADR-0017): {"targets":[{label, task, score, positive,
		// threshold}]}, tenant-defined like a schema: content-scanned, nested
		// keys name-checked.
		"performance_spec": {kind: kindSchemaMap, nullable: true},
	}
	modelVersionStatusFields = map[string]fieldSpec{"status": stringField}
	modelVersionSpecFields   = map[string]fieldSpec{"performance_spec": {kind: kindSchemaMap, nullable: true}}
	baselineFields           = map[string]fieldSpec{
		"id": uuidField, "model_version_id": uuidField, "type": stringField,
		"reference_pointer": {kind: kindString, nullable: true},
		"rolling_days":      {kind: kindNumber, nullable: true}, // Task 39B (ADR-0030)
	}
	// critical_threshold and critical_after: Task 39A (ADR-0029).
	alertRuleFields = map[string]fieldSpec{
		"id": uuidField, "model_version_id": uuidField, "feature_name": stringField,
		"metric_type": stringField, "threshold": {kind: kindNumber}, "comparison": stringField,
		"suppression_window": {kind: kindString, nullable: true}, "enabled": {kind: kindBool},
		"critical_threshold": {kind: kindNumber, nullable: true}, "critical_after": {kind: kindNumber, nullable: true},
	}
	alertRuleChangeFields = map[string]fieldSpec{
		"threshold": {kind: kindNumber}, "comparison": stringField,
		"suppression_window": {kind: kindString, nullable: true}, "enabled": {kind: kindBool},
		"critical_threshold": {kind: kindNumber, nullable: true}, "critical_after": {kind: kindNumber, nullable: true},
	}
	// Alert Engine (Task 19, ADR-0008). No tenant-defined text: the feature
	// name is reachable through alert_rule_id. Times are RFC 3339 strings.
	alertCreatedFields = map[string]fieldSpec{
		"id": uuidField, "alert_rule_id": uuidField, "model_version_id": uuidField,
		"status": stringField, "severity": stringField, "comparison_at_trigger": stringField,
		"first_window_start": stringField, "window_end": stringField, "suppressed_until": stringField,
		"threshold_at_trigger": {kind: kindNumber}, "observed_value": {kind: kindNumber},
	}
	// Nullable: an open alert not created by the engine (none exist in
	// production; the columns are NULL for rows that predate 0019) has no
	// previous suppression state.
	alertReminderFields = map[string]fieldSpec{
		"suppressed_until": {kind: kindString, nullable: true}, "last_notified_at": {kind: kindString, nullable: true},
	}
	// Task 39A (ADR-0029): before/after of a warning that became critical.
	alertEscalatedFields = map[string]fieldSpec{"status": stringField, "severity": stringField}
	// Alerts inbox (Task 33, ADR-0023): before/after of acknowledge and
	// resolve, written by the alert-rule service with the user as actor.
	alertStatusFields = map[string]fieldSpec{
		"status": stringField, "resolved_at": {kind: kindString, nullable: true},
	}
	// Notification Service (Task 20, ADR-0009, OD-12): identifiers and
	// status fields only. Never config, URL, host, recipient (masked or
	// not), secret, ciphertext, verification code or hash, or message
	// body. Times are RFC 3339 strings.
	notificationChannelCreatedFields = map[string]fieldSpec{
		"id": uuidField, "type": stringField, "verified": {kind: kindBool}, "disabled": {kind: kindBool},
		"created_at": stringField,
	}
	notificationChannelVerifiedFields = map[string]fieldSpec{
		"verified": {kind: kindBool}, "verified_at": {kind: kindString, nullable: true},
	}
	notificationChannelDisabledFields = map[string]fieldSpec{
		"disabled_at": {kind: kindString, nullable: true},
	}
	// Backfill (Task 28, ADR-0018): identifiers, the requested UTC days
	// ("YYYY-MM-DD"), the detector version and the status; no metric value.
	reprocessJobFields = map[string]fieldSpec{
		"id": uuidField, "model_version_id": uuidField, "baseline_id": uuidField,
		"from": stringField, "to": stringField, "detector_version": {kind: kindString, nullable: true},
		"status": stringField,
	}
	reprocessJobStatusFields = map[string]fieldSpec{"status": stringField}
	// Model repair (Task 43, ADR-0035): identifiers, days, the target's name
	// and the decision; never costs, a result or a file.
	repairFields = map[string]fieldSpec{
		"id": uuidField, "model_version_id": uuidField, "from": stringField, "to": stringField,
		"target": stringField, "status": stringField,
	}
	repairDecisionFields = map[string]fieldSpec{
		"decision": {kind: kindString, nullable: true}, "chosen": {kind: kindString, nullable: true},
		"created_version_id": {kind: kindUUID, nullable: true},
	}
	trainingSettingFields = map[string]fieldSpec{"enabled": {kind: kindBool}}
	// Accounts (Task 34, ADR-0024): a tenant's users, written by the RBAC
	// service with the owner as actor. Identifiers, role and status only:
	// never the e-mail address or the SSO subject (personal data).
	userFields           = map[string]fieldSpec{"id": uuidField, "role": stringField, "status": stringField}
	userRoleChangeFields = map[string]fieldSpec{"role": stringField}
	// Workspace settings and API keys (Task 35, ADR-0025), written by the
	// RBAC service with the user as actor. Never a key, its hash or any
	// part of it. scopes is the key's scopes joined by spaces; times are
	// RFC 3339 strings.
	tenantChangeFields = map[string]fieldSpec{
		"name":             stringField,
		"retention_policy": {kind: kindSchemaMap},
	}
	tenantStatusFields  = map[string]fieldSpec{"status": stringField}
	apiKeyCreatedFields = map[string]fieldSpec{
		"id": uuidField, "scopes": stringField, "rotated_from": {kind: kindUUID, nullable: true},
	}
	apiKeyRevokedAtFields = map[string]fieldSpec{"revoked_at": {kind: kindString, nullable: true}}
	// Audit log export (Task 36, ADR-0026): the request and its filters,
	// written by the audit service's API with the owner as actor.
	auditExportFields = map[string]fieldSpec{
		"id": uuidField, "from": stringField, "to": stringField,
		"action":        {kind: kindString, nullable: true},
		"resource_type": {kind: kindString, nullable: true},
		"resource_id":   {kind: kindString, nullable: true},
	}
	// Drift results export (Task 39C, ADR-0031): identifiers, the resolution
	// and the UTC days, written by the query service with the user as actor.
	// Never a feature name (tenant-defined).
	driftExportFields = map[string]fieldSpec{
		"id": uuidField, "model_version_id": uuidField, "resolution": stringField,
		"from": stringField, "to": stringField,
	}
)

// auditSchemas: resource type → action → allowlist. The single source of
// truth for what may appear in an audit payload.
var auditSchemas = map[string]map[string]actionSpec{
	"model": {
		"model.created": {fields: modelFields, snapshot: true},
	},
	"model_version": {
		"model_version.created":        {fields: modelVersionFields, snapshot: true},
		"model_version.status_updated": {fields: modelVersionStatusFields},
		// Task 27: before/after = {"performance_spec": … or null}.
		"model_version.performance_spec_updated": {fields: modelVersionSpecFields},
	},
	"baseline": {
		"baseline.created": {fields: baselineFields, snapshot: true},
	},
	// Task 28: created = the job as requested; cancelled = before/after
	// {"status": …}.
	"reprocess_job": {
		"reprocess_job.created":   {fields: reprocessJobFields, snapshot: true},
		"reprocess_job.cancelled": {fields: reprocessJobStatusFields},
	},
	// Task 43: created = the repair as requested; approved and rejected =
	// before/after of the decision; the setting = before/after {"enabled"}.
	"repair": {
		"repair.created":  {fields: repairFields, snapshot: true},
		"repair.approved": {fields: repairDecisionFields},
		"repair.rejected": {fields: repairDecisionFields},
	},
	"training_setting": {
		"training_setting.updated": {fields: trainingSettingFields},
	},
	"alert_rule": {
		"alert_rule.created": {fields: alertRuleFields, snapshot: true},
		"alert_rule.updated": {fields: alertRuleChangeFields},
		"alert_rule.deleted": {fields: alertRuleFields, snapshot: true},
	},
	"alert": {
		"alert.created":         {fields: alertCreatedFields, snapshot: true},
		"alert.reminder_issued": {fields: alertReminderFields},
		"alert.escalated":       {fields: alertEscalatedFields},
		"alert.acknowledged":    {fields: alertStatusFields},
		"alert.resolved":        {fields: alertStatusFields},
	},
	// Task 34: created = an invited user (snapshot after); role_changed =
	// before/after {"role"}; deleted = the removed user (snapshot before).
	"user": {
		"user.created":      {fields: userFields, snapshot: true},
		"user.role_changed": {fields: userRoleChangeFields},
		"user.deleted":      {fields: userFields, snapshot: true},
	},
	// Task 35: updated = before/after of the changed settings; created =
	// a new key (snapshot after; rotated_from names the key it replaces);
	// rotated and revoked = before/after {"revoked_at"} of the old key.
	"tenant": {
		"tenant.updated": {fields: tenantChangeFields},
		// Task 40: the operator's command; before/after {"status"}.
		"tenant.suspended": {fields: tenantStatusFields},
		"tenant.resumed":   {fields: tenantStatusFields},
	},
	"api_key": {
		"api_key.created": {fields: apiKeyCreatedFields, snapshot: true},
		"api_key.rotated": {fields: apiKeyRevokedAtFields},
		"api_key.revoked": {fields: apiKeyRevokedAtFields},
	},
	// Task 36: created = an export request (snapshot after).
	"audit_export": {
		"audit_export.created": {fields: auditExportFields, snapshot: true},
	},
	// Task 39C: created = an export request (snapshot after).
	"drift_export": {
		"drift_export.created": {fields: driftExportFields, snapshot: true},
	},
	"notification_channel": {
		"notification_channel.created":  {fields: notificationChannelCreatedFields, snapshot: true},
		"notification_channel.verified": {fields: notificationChannelVerifiedFields},
		"notification_channel.disabled": {fields: notificationChannelDisabledFields},
	},
}

func lookupAction(resourceType, action string) (actionSpec, bool) {
	actions, ok := auditSchemas[resourceType]
	if !ok {
		return actionSpec{}, false
	}
	spec, ok := actions[action]
	return spec, ok
}

// checkSide validates one decoded payload side against spec. Messages
// name the side and the action only — never a field name or value taken
// from the payload.
func checkSide(obj map[string]any, spec actionSpec, side, action, resourceID string) error {
	for k, v := range obj {
		fs, ok := spec.fields[k]
		if !ok {
			return invalid("%s carries a field that is not allowlisted for %s", side, action)
		}
		if err := checkField(v, fs, side, action); err != nil {
			return err
		}
	}
	if spec.snapshot {
		id, _ := obj["id"].(string)
		if !strings.EqualFold(id, resourceID) {
			return invalid("%s of %s must carry the resource id", side, action)
		}
	}
	return nil
}

func checkField(v any, fs fieldSpec, side, action string) error {
	if v == nil {
		if fs.nullable {
			return nil
		}
		return invalid("%s of %s has a null where a value is required", side, action)
	}
	switch fs.kind {
	case kindString, kindUUID:
		s, ok := v.(string)
		if !ok {
			return invalid("%s of %s has a non-string value in a string field", side, action)
		}
		if fs.kind == kindUUID && !uuidPattern.MatchString(s) {
			return invalid("%s of %s has a malformed id", side, action)
		}
		if sensitiveText(s) {
			return sensitive("%s of %s contains credential-like content", side, action)
		}
	case kindNumber:
		if _, ok := v.(json.Number); !ok {
			return invalid("%s of %s has a non-number value in a number field", side, action)
		}
	case kindBool:
		if _, ok := v.(bool); !ok {
			return invalid("%s of %s has a non-boolean value in a boolean field", side, action)
		}
	case kindSchemaMap:
		m, ok := v.(map[string]any)
		if !ok {
			return invalid("%s of %s has a non-object schema", side, action)
		}
		for name, def := range m {
			// name is a tenant feature name: content-scanned, not
			// name-checked.
			if sensitiveText(name) {
				return sensitive("%s of %s contains credential-like content", side, action)
			}
			if err := checkTenantValue(def, side, action); err != nil {
				return err
			}
		}
	default:
		return invalid("%s of %s has an unsupported field", side, action)
	}
	return nil
}

// checkTenantValue walks a feature definition: nested keys must not be
// sensitive names, and no key or string may contain credential-like
// content.
func checkTenantValue(v any, side, action string) error {
	switch t := v.(type) {
	case string:
		if sensitiveText(t) {
			return sensitive("%s of %s contains credential-like content", side, action)
		}
	case []any:
		for _, e := range t {
			if err := checkTenantValue(e, side, action); err != nil {
				return err
			}
		}
	case map[string]any:
		for k, e := range t {
			if sensitiveKeyName(k) {
				return sensitive("%s of %s contains a sensitive field name inside a schema definition", side, action)
			}
			if sensitiveText(k) {
				return sensitive("%s of %s contains credential-like content", side, action)
			}
			if err := checkTenantValue(e, side, action); err != nil {
				return err
			}
		}
	}
	return nil
}

// ---------------------------------------------------------------------
// Sensitive names and credential-like content
// ---------------------------------------------------------------------

// keyWords splits a field name into lower-case words at non-alphanumeric
// characters and lower→upper case changes: "apiKey", "API_KEY" and
// "x-api-key" all give [... "api" "key"].
func keyWords(k string) []string {
	var words []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			words = append(words, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	var prev rune
	for _, r := range k {
		switch {
		case !unicode.IsLetter(r) && !unicode.IsDigit(r):
			flush()
		case unicode.IsUpper(r) && unicode.IsLower(prev):
			flush()
			cur = append(cur, r)
		default:
			cur = append(cur, r)
		}
		prev = r
	}
	flush()
	return words
}

var sensitiveWords = map[string]bool{
	"password": true, "passwd": true, "passphrase": true, "pwd": true,
	"secret": true, "secrets": true, "credential": true, "credentials": true,
	"authorization": true, "apikey": true, "privatekey": true,
	"accesstoken": true, "refreshtoken": true, "authtoken": true, "clientsecret": true, "hashedkey": true,
}

// keyQualifiers turn a following "key" or "token" into a sensitive name
// ("api key", "access token", "session token", ...).
var keyQualifiers = map[string]bool{"api": true, "private": true, "hashed": true, "access": true, "secret": true, "signing": true, "encryption": true}
var tokenQualifiers = map[string]bool{"access": true, "refresh": true, "auth": true, "id": true, "session": true, "bearer": true, "api": true, "csrf": true}

// sensitiveKeyName reports whether a field name denotes a credential:
// "password", "db_password", "apiKey", "API_KEY", "client-secret",
// "authToken", "bearer_token", or exactly "token" / "bearer". Ordinary words that merely contain such
// letters ("tokenizer", "token_count", "max_tokens", "keyboard") are not.
func sensitiveKeyName(k string) bool {
	words := keyWords(k)
	if len(words) == 1 && (words[0] == "token" || words[0] == "bearer") {
		return true
	}
	for i, w := range words {
		if sensitiveWords[w] {
			return true
		}
		if i > 0 && ((w == "key" && keyQualifiers[words[i-1]]) || (w == "token" && tokenQualifiers[words[i-1]])) {
			return true
		}
	}
	return false
}

// credentialPatterns match content that is a credential whatever field it
// appears in. They are deliberately specific, so that ordinary business
// text (feature names such as "token", descriptions, labels) passes.
var credentialPatterns = []*regexp.Regexp{
	// Authorization header values.
	regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/-]{16,}=*`),
	regexp.MustCompile(`(?i)\bauthorization\s*[:=]\s*\S`),
	// JSON Web Tokens (header and payload are base64url JSON objects).
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{6,}\.eyJ[A-Za-z0-9_-]{6,}\.[A-Za-z0-9_-]{6,}`),
	// PEM private keys.
	regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`),
	// Credentials embedded in a URL: scheme://user:password@host.
	regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s/:@]+:[^\s/@]+@`),
	// key=value / key: value secrets inside free text.
	regexp.MustCompile(`(?i)\b(password|passwd|passphrase|pwd|secret|client[_-]?secret|api[_-]?key|access[_-]?token|refresh[_-]?token|auth[_-]?token|private[_-]?key)\s*[:=]\s*\S`),
	// AWS access key ids.
	regexp.MustCompile(`\b(AKIA|ASIA)[0-9A-Z]{16}\b`),
}

func sensitiveText(s string) bool {
	for _, re := range credentialPatterns {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}
