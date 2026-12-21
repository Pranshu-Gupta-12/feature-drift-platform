package main

// baselineResource is the existing resource in
// packages/rbac-policy/policy.yaml (EDD §23 "R2 Baseline"). Task 14 uses
// only its create and read actions; policy.yaml is not modified.
//
//	owner, admin, ml_engineer → create, read
//	viewer                    → read
//	billing_admin             → neither
//	API-key principals        → neither (they carry no Role)
const baselineResource = "baseline"

const (
	actionCreate = "create"
	actionRead   = "read"
)

// authorizer is satisfied by *rbacpolicy.Policy (and by fakes in tests).
type authorizer interface {
	Authorize(role, resource, action string) bool
}
