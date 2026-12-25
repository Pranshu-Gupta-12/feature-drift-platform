package main

import "strings"

// Route table of the API Gateway (Task 23, ADR-0013).
//
// Every operation of the public contract (packages/schema-contracts/
// openapi/openapi.yaml, server base /v1) appears here exactly once, either
// as a built operation, routed by Envoy to the service that implements it,
// or as a contract-only operation, answered 501 after authentication by
// Envoy's direct-response route (owner decision G4; envoy/envoy.yaml). TestRouteTable_MatchesContract keeps this table and
// the contract identical.
//
// For built operations the authorization rule mirrors the owning service's
// own check (owner decision G3: both checks stay). The services are the
// reference: the gateway never allows what the service would refuse at the
// authentication/authorization stage, and refuses nothing it would allow,
// with one deliberate exception: a request carrying both credential headers
// is refused on every route (the query service's rule, ADR-0004), where the
// OIDC-only services would ignore X-Api-Key.

// authMethods is the set of credential kinds a service accepts.
type authMethods int

const (
	acceptOIDC   authMethods = 1 << iota // Authorization: Bearer <JWT>
	acceptAPIKey                         // X-Api-Key
)

// AuthMethod values set by packages/auth-middleware's authenticators.
const (
	authMethodOIDC   = "oidc"
	authMethodAPIKey = "api_key"
)

// operation is one built operation and the rule its service applies.
type operation struct {
	Method  string
	Pattern string // full path, {name} matches one non-empty segment
	Service string // Envoy cluster / owning service
	Accept  authMethods
	// OIDC principals: rbac-policy Authorize(role, Resource, Action).
	Resource string
	Action   string
	// API-key principals: the scope the key must carry.
	Scope string
}

// contractOnly is an operation of the contract that no service implements
// yet: authenticated callers get 501 "not implemented in this phase" from
// Envoy's direct response (the auth service allows them; it never answers 5xx).
type contractOnly struct {
	Method  string
	Pattern string
}

// Resources and scopes, as each service declares them (rbac.go / handlers.go).
const (
	resModelVersion = "model/model_version" // model-registry-service, query-service
	resBaseline     = "baseline"            // baseline-service
	resAlertRule    = "alert_rule"          // alert-rule-service
	resChannel      = "notification_channel"
	resUsers        = "user/role_management" // rbac-service (Task 34)
	resTenant       = "tenant"               // rbac-service (Task 35)
	resAPIKey       = "api_key"              // rbac-service (Task 35)
	resAuditLog     = "audit_log"            // audit-service (Task 36)
	resBilling      = "billing/invoice"      // billing-service (Task 37)
	resTraining     = "training_setting"     // model-registry-service (Task 43)
	scopeIngest     = "ingest"               // ingestion-service
	scopeQueryRead  = "query:read"           // query-service
)

var builtOperations = []operation{
	// model-registry-service: OIDC only (handlers.go authorize).
	{Method: "POST", Pattern: "/v1/models", Service: "model-registry-service", Accept: acceptOIDC, Resource: resModelVersion, Action: "create"},
	{Method: "GET", Pattern: "/v1/models", Service: "model-registry-service", Accept: acceptOIDC, Resource: resModelVersion, Action: "read"},
	{Method: "GET", Pattern: "/v1/models/{id}", Service: "model-registry-service", Accept: acceptOIDC, Resource: resModelVersion, Action: "read"},
	{Method: "POST", Pattern: "/v1/models/{id}/versions", Service: "model-registry-service", Accept: acceptOIDC, Resource: resModelVersion, Action: "create"},
	// Task 39E (ADR-0033): a model's versions, for the dashboard's Models page.
	{Method: "GET", Pattern: "/v1/models/{id}/versions", Service: "model-registry-service", Accept: acceptOIDC, Resource: resModelVersion, Action: "read"},
	{Method: "PATCH", Pattern: "/v1/models/{id}/versions/{version_id}", Service: "model-registry-service", Accept: acceptOIDC, Resource: resModelVersion, Action: "update"},
	// Task 28 (ADR-0018): reprocess jobs, OIDC only; create and cancel need update.
	{Method: "POST", Pattern: "/v1/models/{id}/versions/{version_id}/reprocess", Service: "model-registry-service", Accept: acceptOIDC, Resource: resModelVersion, Action: "update"},
	{Method: "GET", Pattern: "/v1/models/{id}/versions/{version_id}/reprocess-jobs", Service: "model-registry-service", Accept: acceptOIDC, Resource: resModelVersion, Action: "read"},
	{Method: "GET", Pattern: "/v1/reprocess-jobs/{id}", Service: "model-registry-service", Accept: acceptOIDC, Resource: resModelVersion, Action: "read"},
	{Method: "POST", Pattern: "/v1/reprocess-jobs/{id}/cancel", Service: "model-registry-service", Accept: acceptOIDC, Resource: resModelVersion, Action: "update"},
	// Task 43 (ADR-0035): model repairs, OIDC only; the download needs update too.
	{Method: "POST", Pattern: "/v1/models/{id}/versions/{version_id}/repairs", Service: "model-registry-service", Accept: acceptOIDC, Resource: resModelVersion, Action: "update"},
	{Method: "GET", Pattern: "/v1/models/{id}/versions/{version_id}/repairs", Service: "model-registry-service", Accept: acceptOIDC, Resource: resModelVersion, Action: "read"},
	{Method: "GET", Pattern: "/v1/repairs/{id}", Service: "model-registry-service", Accept: acceptOIDC, Resource: resModelVersion, Action: "read"},
	{Method: "POST", Pattern: "/v1/repairs/{id}/approve", Service: "model-registry-service", Accept: acceptOIDC, Resource: resModelVersion, Action: "update"},
	{Method: "POST", Pattern: "/v1/repairs/{id}/reject", Service: "model-registry-service", Accept: acceptOIDC, Resource: resModelVersion, Action: "update"},
	{Method: "GET", Pattern: "/v1/repairs/{id}/model", Service: "model-registry-service", Accept: acceptOIDC, Resource: resModelVersion, Action: "update"},
	{Method: "GET", Pattern: "/v1/training-setting", Service: "model-registry-service", Accept: acceptOIDC, Resource: resTraining, Action: "read"},
	{Method: "PATCH", Pattern: "/v1/training-setting", Service: "model-registry-service", Accept: acceptOIDC, Resource: resTraining, Action: "update"},
	// baseline-service: OIDC only.
	{Method: "POST", Pattern: "/v1/models/{id}/versions/{version_id}/baselines", Service: "baseline-service", Accept: acceptOIDC, Resource: resBaseline, Action: "create"},
	// Task 32 (ADR-0022): the version's baselines for the dashboard's reprocess form.
	{Method: "GET", Pattern: "/v1/models/{id}/versions/{version_id}/baselines", Service: "baseline-service", Accept: acceptOIDC, Resource: resBaseline, Action: "read"},
	{Method: "GET", Pattern: "/v1/models/{id}/versions/{version_id}/baselines/{baseline_id}", Service: "baseline-service", Accept: acceptOIDC, Resource: resBaseline, Action: "read"},
	// ingestion-service: API key with scope "ingest"; batch upload also takes a person.
	{Method: "POST", Pattern: "/v1/predictions", Service: "ingestion-service", Accept: acceptAPIKey, Scope: scopeIngest},
	// Task 27 (ADR-0017): delayed labels, same credentials as predictions.
	{Method: "POST", Pattern: "/v1/ground-truth", Service: "ingestion-service", Accept: acceptAPIKey, Scope: scopeIngest},
	// Task 38 (ADR-0028): batch upload, same key as predictions; Task 39E
	// (ADR-0033): or a signed-in person who may create model versions.
	{Method: "POST", Pattern: "/v1/predictions/batch-upload/files", Service: "ingestion-service", Accept: acceptOIDC | acceptAPIKey, Resource: resModelVersion, Action: "create", Scope: scopeIngest},
	{Method: "POST", Pattern: "/v1/predictions/batch-upload", Service: "ingestion-service", Accept: acceptOIDC | acceptAPIKey, Resource: resModelVersion, Action: "create", Scope: scopeIngest},
	{Method: "GET", Pattern: "/v1/predictions/batch-upload/{batch_job_id}", Service: "ingestion-service", Accept: acceptOIDC | acceptAPIKey, Resource: resModelVersion, Action: "create", Scope: scopeIngest},
	// alert-rule-service: OIDC only.
	{Method: "POST", Pattern: "/v1/models/{id}/versions/{version_id}/alert-rules", Service: "alert-rule-service", Accept: acceptOIDC, Resource: resAlertRule, Action: "create"},
	{Method: "GET", Pattern: "/v1/models/{id}/versions/{version_id}/alert-rules", Service: "alert-rule-service", Accept: acceptOIDC, Resource: resAlertRule, Action: "read"},
	{Method: "PATCH", Pattern: "/v1/models/{id}/versions/{version_id}/alert-rules/{rule_id}", Service: "alert-rule-service", Accept: acceptOIDC, Resource: resAlertRule, Action: "update"},
	{Method: "DELETE", Pattern: "/v1/models/{id}/versions/{version_id}/alert-rules/{rule_id}", Service: "alert-rule-service", Accept: acceptOIDC, Resource: resAlertRule, Action: "delete"},
	// Task 33 (ADR-0023): the alerts inbox, OIDC only, RBAC on alert_rule (owner decision A3).
	{Method: "GET", Pattern: "/v1/alerts", Service: "alert-rule-service", Accept: acceptOIDC, Resource: resAlertRule, Action: "read"},
	{Method: "PATCH", Pattern: "/v1/alerts/{id}", Service: "alert-rule-service", Accept: acceptOIDC, Resource: resAlertRule, Action: "update"},
	// query-service: OIDC (RBAC read) or API key (scope "query:read").
	{Method: "GET", Pattern: "/v1/models/{id}/versions/{version_id}/drift", Service: "query-service", Accept: acceptOIDC | acceptAPIKey, Resource: resModelVersion, Action: "read", Scope: scopeQueryRead},
	{Method: "GET", Pattern: "/v1/models/{id}/versions/{version_id}/features/{feature}/distribution", Service: "query-service", Accept: acceptOIDC | acceptAPIKey, Resource: resModelVersion, Action: "read", Scope: scopeQueryRead},
	// Task 39C (ADR-0031): downloads of drift results, OIDC only (a key reads
	// the drift endpoint); whoever may read the results may download them.
	{Method: "POST", Pattern: "/v1/export/drift", Service: "query-service", Accept: acceptOIDC, Resource: resModelVersion, Action: "read"},
	{Method: "GET", Pattern: "/v1/export/drift/{job_id}", Service: "query-service", Accept: acceptOIDC, Resource: resModelVersion, Action: "read"},
	{Method: "GET", Pattern: "/v1/export/drift/{job_id}/download", Service: "query-service", Accept: acceptOIDC, Resource: resModelVersion, Action: "read"},
	// notification-service: OIDC only (handlers.go begin).
	{Method: "GET", Pattern: "/v1/notification-channels", Service: "notification-service", Accept: acceptOIDC, Resource: resChannel, Action: "read"}, // Task 44
	{Method: "POST", Pattern: "/v1/notification-channels", Service: "notification-service", Accept: acceptOIDC, Resource: resChannel, Action: "create"},
	{Method: "POST", Pattern: "/v1/notification-channels/{id}/verify", Service: "notification-service", Accept: acceptOIDC, Resource: resChannel, Action: "update"},
	{Method: "DELETE", Pattern: "/v1/notification-channels/{id}", Service: "notification-service", Accept: acceptOIDC, Resource: resChannel, Action: "delete"},
	// Task 34 (ADR-0024): accounts, the Tenant & RBAC service; OIDC only,
	// owner only (policy.yaml "user/role_management", unchanged).
	{Method: "GET", Pattern: "/v1/users", Service: "rbac-service", Accept: acceptOIDC, Resource: resUsers, Action: "read"}, // Task 45
	{Method: "POST", Pattern: "/v1/users/invite", Service: "rbac-service", Accept: acceptOIDC, Resource: resUsers, Action: "create"},
	{Method: "PATCH", Pattern: "/v1/users/{id}/role", Service: "rbac-service", Accept: acceptOIDC, Resource: resUsers, Action: "update"},
	{Method: "DELETE", Pattern: "/v1/users/{id}", Service: "rbac-service", Accept: acceptOIDC, Resource: resUsers, Action: "delete"},
	// Task 35 (ADR-0025): workspace settings (owner only, resource tenant)
	// and API keys (resource api_key); OIDC only (a key never manages keys).
	{Method: "GET", Pattern: "/v1/tenant", Service: "rbac-service", Accept: acceptOIDC, Resource: resTenant, Action: "read"},
	{Method: "PATCH", Pattern: "/v1/tenant", Service: "rbac-service", Accept: acceptOIDC, Resource: resTenant, Action: "update"},
	{Method: "GET", Pattern: "/v1/api-keys", Service: "rbac-service", Accept: acceptOIDC, Resource: resAPIKey, Action: "read"}, // Task 45
	{Method: "POST", Pattern: "/v1/api-keys", Service: "rbac-service", Accept: acceptOIDC, Resource: resAPIKey, Action: "create"},
	{Method: "POST", Pattern: "/v1/api-keys/{id}/rotate", Service: "rbac-service", Accept: acceptOIDC, Resource: resAPIKey, Action: "update"},
	{Method: "DELETE", Pattern: "/v1/api-keys/{id}", Service: "rbac-service", Accept: acceptOIDC, Resource: resAPIKey, Action: "delete"},
	// Task 36 (ADR-0026): the audit log and its export (audit service),
	// owner only (resource audit_log), OIDC only.
	{Method: "GET", Pattern: "/v1/audit-log", Service: "audit-service", Accept: acceptOIDC, Resource: resAuditLog, Action: "read"},
	{Method: "POST", Pattern: "/v1/export/audit-log", Service: "audit-service", Accept: acceptOIDC, Resource: resAuditLog, Action: "create"},
	{Method: "GET", Pattern: "/v1/export/audit-log/{job_id}", Service: "audit-service", Accept: acceptOIDC, Resource: resAuditLog, Action: "read"},
	{Method: "GET", Pattern: "/v1/export/audit-log/{job_id}/download", Service: "audit-service", Accept: acceptOIDC, Resource: resAuditLog, Action: "read"},
	// Task 37 (ADR-0027): usage (billing service), OIDC only; owner, admin
	// and billing admin (policy.yaml "billing/invoice", unchanged).
	{Method: "GET", Pattern: "/v1/usage", Service: "billing-service", Accept: acceptOIDC, Resource: resBilling, Action: "read"},
}

var contractOnlyOperations = []contractOnly{
	{"GET", "/v1/invoices"},
	{"GET", "/v1/internal/tenants/{id}/health"},
	{"POST", "/v1/internal/tenants/{id}/suspend"},
}

// routeKind is the outcome of matching a request against the table.
type routeKind int

const (
	routeNotFound         routeKind = iota // no contract path matches: 404
	routeMethodNotAllowed                  // a contract path matches, not this method: 405
	routeNotImplemented                    // a contract-only operation: allowed, Envoy answers 501
	routeBuilt                             // a built operation
)

// matchRoute classifies method + path. path is the request path without
// the query string, already checked by safePath.
func matchRoute(method, path string) (routeKind, *operation) {
	segs := splitPath(path)
	pathKnown := false
	for i := range builtOperations {
		op := &builtOperations[i]
		if matchSegments(op.Pattern, segs) {
			if op.Method == method {
				return routeBuilt, op
			}
			pathKnown = true
		}
	}
	for _, c := range contractOnlyOperations {
		if matchSegments(c.Pattern, segs) {
			if c.Method == method {
				return routeNotImplemented, nil
			}
			pathKnown = true
		}
	}
	if pathKnown {
		return routeMethodNotAllowed, nil
	}
	return routeNotFound, nil
}

func splitPath(path string) []string {
	return strings.Split(strings.TrimPrefix(path, "/"), "/")
}

// matchSegments reports whether segs matches pattern; a {name} segment
// matches any one non-empty segment, every other segment must be equal.
func matchSegments(pattern string, segs []string) bool {
	ps := splitPath(pattern)
	if len(ps) != len(segs) {
		return false
	}
	for i, p := range ps {
		if strings.HasPrefix(p, "{") && strings.HasSuffix(p, "}") {
			if segs[i] == "" {
				return false
			}
			continue
		}
		if p != segs[i] {
			return false
		}
	}
	return true
}
