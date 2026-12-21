package rbacpolicy

import (
	"strings"
	"testing"
)

// A renamed or unknown top-level key must fail the load instead of
// decoding to an empty grant table (which would silently deny everyone).
func TestLoadFrom_RejectsUnknownOrMissingKeys(t *testing.T) {
	valid := string(policyYAML)
	cases := map[string]string{
		"renamed grants key": strings.Replace(valid, "\ngrants:", "\ngrant:", 1),
		"unknown extra key":  valid + "\nextra: true\n",
		"wrong version":      strings.Replace(valid, "\nversion: 1", "\nversion: 2", 1),
		"no grants":          "version: 1\nroles: [owner]\nresources: [baseline]\n",
	}
	for name, doc := range cases {
		if doc == valid {
			t.Fatalf("%s: test document was not modified (policy.yaml layout changed?)", name)
		}
		if _, err := loadFrom([]byte(doc)); err == nil {
			t.Errorf("%s: loadFrom accepted an invalid policy", name)
		}
	}
	if _, err := loadFrom(policyYAML); err != nil {
		t.Fatalf("embedded policy.yaml: %v", err)
	}
}
