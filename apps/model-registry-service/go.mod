module github.com/feature-drift-platform/apps/model-registry-service

go 1.22

// Local monorepo dependencies. Neither packages/auth-middleware nor
// packages/rbac-policy is published anywhere — both are sibling
// directories in this same repo, each its own Go module (per the
// established Task 8 pattern: packages/*'s shared libraries are
// separate modules, not a shared root go.mod). replace points require
// at the real local source instead of a nonexistent registry entry.
replace github.com/feature-drift-platform/packages/auth-middleware => ../../packages/auth-middleware

replace github.com/feature-drift-platform/packages/rbac-policy => ../../packages/rbac-policy

// Producer library of the Platform Audit Capability (ADR-0006).
replace github.com/feature-drift-platform/packages/audit => ../../packages/audit

// Same sandbox network-allowlist workaround as
// packages/auth-middleware/go.mod (see that file's comment): this
// sandbox's egress allowlist includes github.com/codeload.github.com
// but not gopkg.in/golang.org/proxy.golang.org, so these
// transitive/test-only dependencies pulled in via auth-middleware and
// pgx are routed through their canonical GitHub mirrors. Not needed in
// a normal internet-connected environment; the resolved module
// versions and content are unchanged either way.
// r3: gopkg.in/yaml.v3 resolves from its canonical module path. The former
// github.com/go-yaml/yaml v3.0.1+incompatible replacement is not a valid
// module version for a standard Go toolchain (proxy.golang.org: 404).

replace gopkg.in/check.v1 => github.com/go-check/check v0.0.0-20201130134442-10cb98267c6c

replace golang.org/x/crypto => github.com/golang/crypto v0.17.0

replace golang.org/x/text => github.com/golang/text v0.14.0

replace golang.org/x/sync => github.com/golang/sync v0.1.0

replace golang.org/x/oauth2 => github.com/golang/oauth2 v0.13.0

require (
	github.com/feature-drift-platform/packages/audit v0.0.0-00010101000000-000000000000
	github.com/feature-drift-platform/packages/auth-middleware v0.0.0-00010101000000-000000000000
	github.com/feature-drift-platform/packages/rbac-policy v0.0.0-00010101000000-000000000000
	github.com/google/uuid v1.6.0
	github.com/jackc/pgx/v5 v5.5.5
)

require (
	github.com/cespare/xxhash/v2 v2.2.0 // indirect
	github.com/coreos/go-oidc/v3 v3.10.0 // indirect
	github.com/dgryski/go-rendezvous v0.0.0-20200823014737-9f7001d12a5f // indirect
	github.com/go-jose/go-jose/v4 v4.0.1 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20221227161230-091c0ba34f0a // indirect
	github.com/jackc/puddle/v2 v2.2.1 // indirect
	github.com/redis/go-redis/v9 v9.6.1 // indirect
	golang.org/x/crypto v0.19.0 // indirect
	golang.org/x/oauth2 v0.13.0 // indirect
	golang.org/x/sync v0.1.0 // indirect
	golang.org/x/text v0.14.0 // indirect
	gopkg.in/yaml.v3 v3.0.1 // indirect
)
