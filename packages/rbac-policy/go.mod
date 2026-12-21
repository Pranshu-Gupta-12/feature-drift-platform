module github.com/feature-drift-platform/packages/rbac-policy

go 1.22

// See packages/auth-middleware/go.mod for the identical rationale: this
// sandbox's egress allowlist includes github.com/codeload.github.com
// but not gopkg.in, so gopkg.in/yaml.v3 is routed through its canonical
// GitHub mirror. A normal internet-connected environment does not need
// this replace — the resolved module content is unchanged either way.
// r3: gopkg.in/yaml.v3 resolves from its canonical module path. The former
// github.com/go-yaml/yaml v3.0.1+incompatible replacement is not a valid
// module version for a standard Go toolchain (proxy.golang.org: 404).

replace gopkg.in/check.v1 => github.com/go-check/check v0.0.0-20201130134442-10cb98267c6c

require gopkg.in/yaml.v3 v3.0.1
