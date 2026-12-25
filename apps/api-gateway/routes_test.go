package main

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// T23: the gateway's table is exactly the contract: every operation of
// openapi.yaml (server base /v1) is either built (routed) or contract-only
// (501), none is both, none is missing and none is invented.
func TestRouteTable_MatchesContract(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "packages", "schema-contracts", "openapi", "openapi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Servers []struct {
			URL string `yaml:"url"`
		} `yaml:"servers"`
		Paths map[string]map[string]yaml.Node `yaml:"paths"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Servers) != 1 || !strings.HasSuffix(doc.Servers[0].URL, "/v1") {
		t.Fatalf("contract server base is not /v1: %+v", doc.Servers)
	}
	contract := map[string]bool{}
	for p, ops := range doc.Paths {
		for m := range ops {
			switch m {
			case "get", "post", "put", "patch", "delete":
				contract[strings.ToUpper(m)+" /v1"+p] = true
			}
		}
	}
	table := map[string]string{}
	add := func(k, kind string) {
		if prev, dup := table[k]; dup {
			t.Fatalf("%s listed twice (%s, %s)", k, prev, kind)
		}
		table[k] = kind
	}
	for _, op := range builtOperations {
		add(op.Method+" "+op.Pattern, "built")
	}
	for _, c := range contractOnlyOperations {
		add(c.Method+" "+c.Pattern, "contract-only")
	}
	var missing, extra []string
	for k := range contract {
		if _, ok := table[k]; !ok {
			missing = append(missing, k)
		}
	}
	for k := range table {
		if !contract[k] {
			extra = append(extra, k)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing) > 0 || len(extra) > 0 {
		t.Fatalf("route table differs from openapi.yaml: missing %v, not in contract %v", missing, extra)
	}
	// Task 27: POST /v1/ground-truth moved from contract-only to built.
	// Task 28: the two reprocess operations moved to built, two were added.
	// Task 32: listBaselines added to the contract and built.
	// Task 33: listAlerts and updateAlert moved from contract-only to built.
	// Task 34: the three user operations moved from contract-only to built.
	// Task 35: the two tenant and three API-key operations moved to built.
	// Task 36: the two audit-log operations moved to built, two were added.
	// Task 37: getUsage moved from contract-only to built.
	// Task 38: registerBatchUpload moved to built, two were added.
	// Task 39C: the three drift export operations were added.
	// Task 39E: listModelVersions was added.
	// Task 43: the six repair and two training-setting operations were added.
	// Task 44: listNotificationChannels was added.
	// Task 40: the two /internal/tenants operations left the contract (the
	// operator's commands of the RBAC service replace them).
	if len(builtOperations) != 56 || len(contractOnlyOperations) != 1 {
		t.Fatalf("built %d, contract-only %d; want 56 and 1", len(builtOperations), len(contractOnlyOperations))
	}
}

func TestMatchRoute(t *testing.T) {
	cases := []struct {
		method, path string
		want         routeKind
		service      string
	}{
		{"GET", "/v1/models", routeBuilt, "model-registry-service"},
		{"POST", "/v1/models/m1/versions", routeBuilt, "model-registry-service"},
		{"GET", "/v1/models/m1/versions", routeBuilt, "model-registry-service"}, // Task 39E
		{"GET", "/v1/models/m1/versions/v1/baselines/b1", routeBuilt, "baseline-service"},
		{"GET", "/v1/models/m1/versions/v1/baselines", routeBuilt, "baseline-service"}, // Task 32
		{"GET", "/v1/models/m1/versions/v1/alert-rules", routeBuilt, "alert-rule-service"},
		{"GET", "/v1/models/m1/versions/v1/drift", routeBuilt, "query-service"},
		{"GET", "/v1/models/m1/versions/v1/features/age/distribution", routeBuilt, "query-service"},
		{"POST", "/v1/predictions", routeBuilt, "ingestion-service"},
		{"DELETE", "/v1/notification-channels/c1", routeBuilt, "notification-service"},
		{"GET", "/v1/notification-channels", routeBuilt, "notification-service"}, // Task 44
		{"GET", "/v1/notification-channels/c1", routeMethodNotAllowed, ""},
		{"POST", "/v1/predictions/batch-upload", routeBuilt, "ingestion-service"}, // Task 38
		{"POST", "/v1/predictions/batch-upload/files", routeBuilt, "ingestion-service"},
		{"GET", "/v1/predictions/batch-upload/j1", routeBuilt, "ingestion-service"},
		{"GET", "/v1/predictions/batch-upload", routeMethodNotAllowed, ""},
		{"POST", "/v1/predictions/batch-upload/j1", routeMethodNotAllowed, ""},
		{"GET", "/v1/alerts", routeBuilt, "alert-rule-service"}, // Task 33
		{"PATCH", "/v1/alerts/a1", routeBuilt, "alert-rule-service"},
		{"GET", "/v1/usage", routeBuilt, "billing-service"}, // Task 37
		{"POST", "/v1/usage", routeMethodNotAllowed, ""},
		{"POST", "/v1/users/invite", routeBuilt, "rbac-service"}, // Task 34
		{"PATCH", "/v1/users/u1/role", routeBuilt, "rbac-service"},
		{"DELETE", "/v1/users/u1", routeBuilt, "rbac-service"},
		{"GET", "/v1/users/u1", routeMethodNotAllowed, ""},
		{"POST", "/v1/api-keys", routeBuilt, "rbac-service"}, // Task 35
		{"POST", "/v1/api-keys/k1/rotate", routeBuilt, "rbac-service"},
		{"DELETE", "/v1/api-keys/k1", routeBuilt, "rbac-service"},
		{"GET", "/v1/api-keys", routeBuilt, "rbac-service"}, // Task 45
		{"GET", "/v1/api-keys/k1", routeMethodNotAllowed, ""},
		{"GET", "/v1/users", routeBuilt, "rbac-service"},
		{"POST", "/v1/users", routeMethodNotAllowed, ""},
		{"PATCH", "/v1/tenant", routeBuilt, "rbac-service"},
		{"GET", "/v1/invoices", routeNotImplemented, ""},
		{"GET", "/v1/audit-log", routeBuilt, "audit-service"}, // Task 36
		{"POST", "/v1/export/audit-log", routeBuilt, "audit-service"},
		{"GET", "/v1/export/audit-log/j1", routeBuilt, "audit-service"},
		{"GET", "/v1/export/audit-log/j1/download", routeBuilt, "audit-service"},
		{"DELETE", "/v1/export/audit-log/j1", routeMethodNotAllowed, ""},
		{"POST", "/v1/export/drift", routeBuilt, "query-service"}, // Task 39C
		{"GET", "/v1/export/drift/j1", routeBuilt, "query-service"},
		{"GET", "/v1/export/drift/j1/download", routeBuilt, "query-service"},
		{"GET", "/v1/export/drift", routeMethodNotAllowed, ""},
		{"GET", "/v1/internal/tenants/t1/health", routeNotFound, ""}, // Task 40
		{"POST", "/v1/internal/tenants/t1/suspend", routeNotFound, ""},
		{"POST", "/v1/models/m1/versions/v1/reprocess", routeBuilt, "model-registry-service"}, // Task 28
		{"POST", "/v1/reprocess-jobs/j1/cancel", routeBuilt, "model-registry-service"},
		{"POST", "/v1/repairs/r1/approve", routeBuilt, "model-registry-service"}, // Task 43
		{"DELETE", "/v1/repairs/r1", routeMethodNotAllowed, ""},
		{"POST", "/v1/training-setting", routeMethodNotAllowed, ""},
		{"GET", "/v1/tenant", routeBuilt, "rbac-service"},
		{"PUT", "/v1/models", routeMethodNotAllowed, ""},
		{"GET", "/v1/predictions", routeMethodNotAllowed, ""},
		{"GET", "/v1/models/", routeNotFound, ""}, // empty {id}
		{"GET", "/v1/models/m1/", routeNotFound, ""},
		{"GET", "/v2/models", routeNotFound, ""},
		{"GET", "/internal/tenants/t1/health", routeNotFound, ""},
		{"GET", "/", routeNotFound, ""},
	}
	for _, c := range cases {
		kind, op := matchRoute(c.method, c.path)
		if kind != c.want {
			t.Errorf("%s %s: kind %d, want %d", c.method, c.path, kind, c.want)
			continue
		}
		if c.service != "" && (op == nil || op.Service != c.service) {
			t.Errorf("%s %s: routed to %+v, want %s", c.method, c.path, op, c.service)
		}
	}
}
