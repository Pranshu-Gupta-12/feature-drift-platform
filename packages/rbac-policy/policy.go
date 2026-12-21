// Package rbacpolicy is the minimum necessary runtime evaluator for
// packages/rbac-policy/policy.yaml, added for Task 11's first real
// consumer (apps/model-registry-service).
//
// Task 7's README (packages/rbac-policy/README.md) explicitly deferred
// "any authorize() function, in any language, anywhere" because no
// authenticated caller existed yet to need one. Task 11 is that first
// caller, so this file adds exactly the evaluator apps/model-registry-service
// needs — nothing more:
//
//   - It loads policy.yaml (embedded at build time via go:embed, so the
//     compiled binary can never silently run against a stale copy) and
//     parses it into an in-memory grant table.
//   - It exposes a single Authorize(role, resource, action) decision.
//
// policy.yaml itself is untouched: this file reads it, it does not
// replace it, fork it, or hand-duplicate its grant matrix (a hand-copy
// would drift the way policy.yaml's own header comment warns against —
// "THIS FILE IS THE SINGLE SOURCE OF TRUTH"). validate_policy.py
// (Task 7) remains the tool that checks policy.yaml against the EDD;
// this package only checks that it can load and evaluate whatever
// policy.yaml currently says.
package rbacpolicy

import (
	"bytes"
	_ "embed"
	"fmt"

	"gopkg.in/yaml.v3"
)

//go:embed policy.yaml
var policyYAML []byte

// rawPolicy mirrors policy.yaml's exact top-level shape (version,
// roles, resources, grants) so yaml.Unmarshal can decode it directly —
// see policy.yaml's own "Semantics" header comment for what each field
// means. Field names match the YAML keys via struct tags, and Load
// decodes with KnownFields(true), so an unknown or renamed top-level key
// (say "grant" for "grants") is a load error instead of silently
// decoding to an empty grant table that denies everyone.
type rawPolicy struct {
	Version   int                            `yaml:"version"`
	Roles     []string                       `yaml:"roles"`
	Resources []string                       `yaml:"resources"`
	Grants    map[string]map[string][]string `yaml:"grants"`
}

// Policy is the parsed, ready-to-query form of policy.yaml. The zero
// value is not usable — construct one with Load or MustLoad.
type Policy struct {
	roles     map[string]bool
	resources map[string]bool
	// grants[role][resource] is the set of actions granted to role on
	// resource. A (role, resource) pair absent from this map — or
	// present with an action not in its set — is an implicit deny,
	// exactly as policy.yaml's header comment specifies: "absence is
	// the only deny mechanism, by design."
	grants map[string]map[string]map[string]bool
}

// Load parses policyYAML (the embedded contents of policy.yaml at
// build time) into a queryable Policy. It returns an error if the
// embedded file fails to parse as YAML — it does NOT independently
// re-validate policy.yaml's content against the EDD (that is
// validate_policy.py's job, run separately in CI); Load only needs
// policy.yaml to be well-formed enough to build a grant table from.
func Load() (*Policy, error) {
	return loadFrom(policyYAML)
}

// loadFrom parses a policy document; Load passes the embedded policy.yaml.
func loadFrom(data []byte) (*Policy, error) {
	var raw rawPolicy
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("rbacpolicy: failed to parse embedded policy.yaml: %w", err)
	}

	if raw.Version != 1 {
		return nil, fmt.Errorf("rbacpolicy: embedded policy.yaml has version %d, want 1", raw.Version)
	}
	if len(raw.Grants) == 0 {
		return nil, fmt.Errorf("rbacpolicy: embedded policy.yaml has no grants")
	}
	if len(raw.Roles) == 0 {
		return nil, fmt.Errorf("rbacpolicy: embedded policy.yaml has no roles")
	}
	if len(raw.Resources) == 0 {
		return nil, fmt.Errorf("rbacpolicy: embedded policy.yaml has no resources")
	}

	p := &Policy{
		roles:     make(map[string]bool, len(raw.Roles)),
		resources: make(map[string]bool, len(raw.Resources)),
		grants:    make(map[string]map[string]map[string]bool, len(raw.Roles)),
	}
	for _, r := range raw.Roles {
		p.roles[r] = true
	}
	for _, r := range raw.Resources {
		p.resources[r] = true
	}

	for role, resourceGrants := range raw.Grants {
		if !p.roles[role] {
			return nil, fmt.Errorf("rbacpolicy: embedded policy.yaml grants list unknown role %q", role)
		}
		p.grants[role] = make(map[string]map[string]bool, len(resourceGrants))
		for resource, actions := range resourceGrants {
			if !p.resources[resource] {
				return nil, fmt.Errorf("rbacpolicy: embedded policy.yaml grants role %q an unknown resource %q", role, resource)
			}
			actionSet := make(map[string]bool, len(actions))
			for _, a := range actions {
				actionSet[a] = true
			}
			p.grants[role][resource] = actionSet
		}
	}

	return p, nil
}

// MustLoad calls Load and panics on error. Intended for package-level
// initialization (main.go wiring) where a malformed embedded
// policy.yaml is a build-time defect, not a runtime condition any
// caller could meaningfully recover from.
func MustLoad() *Policy {
	p, err := Load()
	if err != nil {
		panic(err)
	}
	return p
}

// Authorize reports whether role may perform action on resource,
// per policy.yaml's grant matrix. It returns false (deny) for:
//   - an empty role (e.g. an API-key-authenticated Principal, which
//     never carries a human RBAC role — see
//     packages/auth-middleware/apikey_authenticator.go)
//   - a role, resource, or action not present in policy.yaml at all
//   - any (role, resource) pair with no grants entry
//   - a granted resource whose action set does not include action
//
// There is no wildcard and no role inheritance, matching policy.yaml's
// documented semantics exactly.
func (p *Policy) Authorize(role, resource, action string) bool {
	if role == "" || resource == "" || action == "" {
		return false
	}
	resourceGrants, ok := p.grants[role]
	if !ok {
		return false
	}
	actions, ok := resourceGrants[resource]
	if !ok {
		return false
	}
	return actions[action]
}

// Roles returns the set of roles policy.yaml defines, for callers
// (tests, mainly) that want to iterate over all of them without
// hand-duplicating the list.
func (p *Policy) Roles() []string {
	roles := make([]string, 0, len(p.roles))
	for r := range p.roles {
		roles = append(roles, r)
	}
	return roles
}
