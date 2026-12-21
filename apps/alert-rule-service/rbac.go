package main

// alertRuleResource is the existing resource in
// packages/rbac-policy/policy.yaml (EDD §23). policy.yaml is not modified:
//
//	owner, admin, ml_engineer → create, read, update, delete
//	viewer                    → read
//	billing_admin             → none
const alertRuleResource = "alert_rule"

const (
	actionCreate = "create"
	actionRead   = "read"
	actionUpdate = "update"
	actionDelete = "delete"
)

// authorizer is satisfied by *rbacpolicy.Policy (and by fakes in tests).
type authorizer interface {
	Authorize(role, resource, action string) bool
}
