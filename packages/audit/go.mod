module github.com/feature-drift-platform/packages/audit

go 1.22

// Producer library of the Platform Audit Capability (ADR-0006). It depends
// only on pgx so that every producing service (model-registry, baseline,
// alert-rule) can import it without new third-party modules. The
// protobuf types for audit.events live in apps/audit-service, the only
// component that publishes or consumes Kafka messages.
//
// Same sandbox network-allowlist workaround (and the same pinned
// versions) as apps/baseline-service/go.mod: golang.org modules resolve
// through their canonical GitHub mirrors. Not needed in a normal
// internet-connected environment.
// r3: gopkg.in/yaml.v3 resolves from its canonical module path. The former
// github.com/go-yaml/yaml v3.0.1+incompatible replacement is not a valid
// module version for a standard Go toolchain (proxy.golang.org: 404).

replace gopkg.in/check.v1 => github.com/go-check/check v0.0.0-20201130134442-10cb98267c6c

replace golang.org/x/crypto => github.com/golang/crypto v0.17.0

replace golang.org/x/text => github.com/golang/text v0.14.0

replace golang.org/x/sync => github.com/golang/sync v0.1.0

require github.com/jackc/pgx/v5 v5.5.5

require (
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20221227161230-091c0ba34f0a // indirect
	github.com/jackc/puddle/v2 v2.2.1 // indirect
	golang.org/x/crypto v0.19.0 // indirect
	golang.org/x/sync v0.1.0 // indirect
	golang.org/x/text v0.14.0 // indirect
)
