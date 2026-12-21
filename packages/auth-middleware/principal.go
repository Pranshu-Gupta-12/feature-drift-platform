// Package authmiddleware provides the shared authentication framework
// used by every service that accepts direct external traffic (EDD §22,
// §25). This file defines Principal — the trusted, authenticated
// identity that results from a successful Authenticate call.
//
// Task 8 scope note: this package defines the shape of an authenticated
// identity and the machinery to carry it through a request. It does NOT
// verify any credential itself — that is Task 9 (API keys) and Task 10
// (OIDC), each of which will provide a concrete Authenticator
// implementation (see authenticator.go).
package authmiddleware

// Principal is the authenticated identity attached to a request after
// a successful Authenticate call. Every field is derived exclusively
// from a verified credential — never from anything client-supplied in
// the request body/path/query (EDD §28: "deriving tenant_id exclusively
// from the authenticated principal... never trusting a client-supplied
// tenant identifier").
type Principal struct {
	// TenantID identifies which tenant this request is scoped to. This
	// is the ONLY trusted source of tenant context in the system —
	// EDD §28's tenant-spoofing mitigation depends on TenantID always
	// coming from here, never from a request parameter. A future
	// service using this package is expected to set the PostgreSQL RLS
	// session variable (`SET LOCAL app.tenant_id`, see
	// packages/db-schema/README.md) from this field after
	// authentication succeeds.
	TenantID string

	// Subject identifies the authenticated principal itself: a user ID
	// for a human/JWT-authenticated request, or an API key ID for a
	// machine-authenticated request. Task 8 does not define which of
	// these it is beyond "an identifier" — that distinction is carried
	// by AuthMethod below, and concrete population is Task 9/10's job.
	Subject string

	// Role is the principal's role, one of the 5 values defined by EDD
	// §23 / packages/db-schema's users.role CHECK constraint: "owner",
	// "admin", "ml_engineer", "viewer", "billing_admin". This package
	// does not validate the value against that set at runtime — see
	// authenticator_test.go for the compatibility check performed at
	// test time — because enforcing it here would require this package
	// to depend on packages/rbac-policy or packages/db-schema, which
	// Task 8 does not require and which would add coupling beyond this
	// task's scope.
	Role string

	// Scopes is the set of fine-grained permissions attached to this
	// principal specifically (e.g. an ingest-only API key's scopes,
	// EDD §22: "an ingest-only key cannot read data or manage config").
	// Distinct from Role: Role feeds the RBAC policy matrix
	// (packages/rbac-policy), Scopes is an additional, narrower
	// restriction an individual credential may carry on top of that.
	// Task 8 defines the field; populating it meaningfully is Task 9's
	// (API keys) and Task 10's (OIDC token scopes) job.
	Scopes []string

	// AuthMethod records how this Principal was authenticated (e.g.
	// "api_key" or "oidc"), matching EDD §22's explicit statement that
	// "two distinct authentication surfaces exist and must not be
	// conflated." Task 8 does not define a fixed enum of values here —
	// each concrete Authenticator (Task 9, Task 10) is responsible for
	// setting a value meaningful to it.
	AuthMethod string
}
