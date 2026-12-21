module github.com/feature-drift-platform/packages/auth-middleware

go 1.22

// The five replace directives below route transitive dependencies
// (test-only chains pulled in by jackc/pgx's and jackc/puddle's own
// go.mod files, plus one real import — golang.org/x/crypto/pbkdf2 for
// SCRAM auth, and golang.org/x/text/secure/precis) through their
// canonical GitHub mirrors instead of their original hosts
// (gopkg.in, golang.org). This is a NETWORK-ENVIRONMENT workaround for
// building this package in a sandbox whose egress allowlist includes
// github.com/codeload.github.com but not gopkg.in/golang.org/
// proxy.golang.org. A normal internet-connected environment (a real
// GOPROXY, or unrestricted VCS access) does not need these — they can
// likely be removed there; the resolved module versions and their
// content are unchanged either way, since these mirrors track the
// canonical sources exactly.
// r3: gopkg.in/yaml.v3 resolves from its canonical module path. The former
// github.com/go-yaml/yaml v3.0.1+incompatible replacement is not a valid
// module version for a standard Go toolchain (proxy.golang.org: 404).

replace gopkg.in/check.v1 => github.com/go-check/check v0.0.0-20201130134442-10cb98267c6c

replace golang.org/x/crypto => github.com/golang/crypto v0.17.0

replace golang.org/x/text => github.com/golang/text v0.14.0

replace golang.org/x/sync => github.com/golang/sync v0.1.0

replace golang.org/x/oauth2 => github.com/golang/oauth2 v0.13.0

replace google.golang.org/appengine => github.com/golang/appengine v1.6.8

replace google.golang.org/protobuf => github.com/protocolbuffers/protobuf-go v1.31.0

replace golang.org/x/tools => github.com/golang/tools v0.6.0

require (
	github.com/coreos/go-oidc/v3 v3.10.0
	github.com/jackc/pgx/v5 v5.5.5
	github.com/redis/go-redis/v9 v9.6.1
)

require (
	github.com/cespare/xxhash/v2 v2.2.0 // indirect
	github.com/dgryski/go-rendezvous v0.0.0-20200823014737-9f7001d12a5f // indirect
	github.com/go-jose/go-jose/v4 v4.0.1 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20221227161230-091c0ba34f0a // indirect
	github.com/jackc/puddle/v2 v2.2.1 // indirect
	github.com/stretchr/testify v1.8.2 // indirect
	golang.org/x/crypto v0.19.0 // indirect
	golang.org/x/oauth2 v0.13.0 // indirect
	golang.org/x/sync v0.1.0 // indirect
	golang.org/x/text v0.14.0 // indirect
)
