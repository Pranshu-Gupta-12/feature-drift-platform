package main

// modelVersionResource is the single resource key policy.yaml uses
// for BOTH /v1/models and /v1/models/{id}/versions endpoints —
// packages/rbac-policy/policy.yaml's header comment states this
// explicitly: "Model / Model Version as ONE resource type, not two",
// mirroring EDD §23's diagram. This service therefore checks every
// one of its 5 endpoints against this single resource key; there is
// no separate "model" vs "model_version" grant to distinguish.
const modelVersionResource = "model/model_version"

// RBAC actions, matching packages/rbac-policy/policy.yaml's action
// vocabulary (create, read, update, delete) exactly. This service
// never performs delete (no DELETE endpoint is in Task 11's scope),
// so that action is never checked here, but the constant exists for
// completeness/clarity against the policy file.
const (
	actionCreate = "create"
	actionRead   = "read"
	actionUpdate = "update"
)

// authorizer is the minimal seam handlers.go depends on for RBAC
// decisions — satisfied by *rbacpolicy.Policy in production
// (main.go) and by a fake in handler tests, mirroring the same
// interface-for-testability pattern packages/auth-middleware/apikey_lookup.go
// already establishes for its own dependency.
type authorizer interface {
	Authorize(role, resource, action string) bool
}
