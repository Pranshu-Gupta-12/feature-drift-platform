module github.com/feature-drift-platform/apps/api-gateway

go 1.22

// Local monorepo dependencies — same pattern as apps/query-service/go.mod.
replace github.com/feature-drift-platform/packages/auth-middleware => ../../packages/auth-middleware

replace github.com/feature-drift-platform/packages/rbac-policy => ../../packages/rbac-policy

// Same sandbox network-allowlist workaround (and the same pinned versions)
// as apps/query-service/go.mod: these modules resolve through their
// canonical GitHub mirrors. Not needed in a normal internet-connected
// environment. No module is new to the repository (ADR-0013); browser
// login (Task 24, ADR-0014) uses go-oidc and x/oauth2 directly, both
// already required through packages/auth-middleware.

replace gopkg.in/check.v1 => github.com/go-check/check v0.0.0-20201130134442-10cb98267c6c

replace golang.org/x/crypto => github.com/golang/crypto v0.17.0

replace golang.org/x/text => github.com/golang/text v0.14.0

replace golang.org/x/sync => github.com/golang/sync v0.1.0

replace golang.org/x/oauth2 => github.com/golang/oauth2 v0.13.0

require (
	github.com/coreos/go-oidc/v3 v3.10.0
	github.com/feature-drift-platform/packages/auth-middleware v0.0.0-00010101000000-000000000000
	github.com/feature-drift-platform/packages/rbac-policy v0.0.0-00010101000000-000000000000
	github.com/jackc/pgx/v5 v5.5.5
	github.com/redis/go-redis/v9 v9.6.1
	golang.org/x/oauth2 v0.13.0
)

// Test-only: miniredis (rate-limit scripts, as apps/ingestion-service), yaml.v3
// (route table vs openapi.yaml, as packages/rbac-policy).
require (
	github.com/alicebob/miniredis/v2 v2.33.0
	gopkg.in/yaml.v3 v3.0.1
)

require (
	github.com/alicebob/gopher-json v0.0.0-20200520072559-a9ecdc9d1d3a // indirect
	github.com/cespare/xxhash/v2 v2.2.0 // indirect
	github.com/dgryski/go-rendezvous v0.0.0-20200823014737-9f7001d12a5f // indirect
	github.com/go-jose/go-jose/v4 v4.0.1 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20221227161230-091c0ba34f0a // indirect
	github.com/jackc/puddle/v2 v2.2.1 // indirect
	github.com/yuin/gopher-lua v1.1.1 // indirect
	golang.org/x/crypto v0.19.0 // indirect
	golang.org/x/sync v0.1.0 // indirect
	golang.org/x/text v0.14.0 // indirect
)
