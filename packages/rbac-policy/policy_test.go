package rbacpolicy

import "testing"

// The 5 roles and the "model/model_version" resource, matching
// policy.yaml exactly (see that file, and validate_policy.py's
// EXPECTED_ROLES / EXPECTED_MATRIX for the independently-verified
// source of these constants). apps/model-registry-service is the only
// consumer of this resource key today, hence the focus here.
const modelVersionResource = "model/model_version"

func TestLoad_Succeeds(t *testing.T) {
	p, err := Load()
	if err != nil {
		t.Fatalf("Load() returned an error: %v", err)
	}
	if p == nil {
		t.Fatal("Load() returned a nil Policy with a nil error")
	}
}

func TestLoad_HasExactlyTheFiveEDDRoles(t *testing.T) {
	p, err := Load()
	if err != nil {
		t.Fatalf("Load() returned an error: %v", err)
	}

	want := map[string]bool{
		"owner":         true,
		"admin":         true,
		"ml_engineer":   true,
		"viewer":        true,
		"billing_admin": true,
	}

	got := p.Roles()
	if len(got) != len(want) {
		t.Fatalf("Roles(): got %d roles %v, want %d roles", len(got), got, len(want))
	}
	for _, r := range got {
		if !want[r] {
			t.Errorf("Roles(): unexpected role %q", r)
		}
	}
}

func TestAuthorize_ModelVersionResource_FullCRUDRoles(t *testing.T) {
	p, err := Load()
	if err != nil {
		t.Fatalf("Load() returned an error: %v", err)
	}

	// owner, admin, ml_engineer each hold full CRUD on
	// "model/model_version" per policy.yaml.
	fullCRUDRoles := []string{"owner", "admin", "ml_engineer"}
	actions := []string{"create", "read", "update", "delete"}

	for _, role := range fullCRUDRoles {
		for _, action := range actions {
			if !p.Authorize(role, modelVersionResource, action) {
				t.Errorf("Authorize(%q, %q, %q) = false, want true", role, modelVersionResource, action)
			}
		}
	}
}

func TestAuthorize_Viewer_ReadOnly(t *testing.T) {
	p, err := Load()
	if err != nil {
		t.Fatalf("Load() returned an error: %v", err)
	}

	if !p.Authorize("viewer", modelVersionResource, "read") {
		t.Error(`Authorize("viewer", modelVersionResource, "read") = false, want true`)
	}
	for _, action := range []string{"create", "update", "delete"} {
		if p.Authorize("viewer", modelVersionResource, action) {
			t.Errorf("Authorize(\"viewer\", modelVersionResource, %q) = true, want false (viewer is read-only)", action)
		}
	}
}

func TestAuthorize_BillingAdmin_DeniedEntirely(t *testing.T) {
	p, err := Load()
	if err != nil {
		t.Fatalf("Load() returned an error: %v", err)
	}

	for _, action := range []string{"create", "read", "update", "delete"} {
		if p.Authorize("billing_admin", modelVersionResource, action) {
			t.Errorf("Authorize(\"billing_admin\", modelVersionResource, %q) = true, want false (billing_admin has no model/model_version grant)", action)
		}
	}
}

func TestAuthorize_EmptyRole_AlwaysDenied(t *testing.T) {
	p, err := Load()
	if err != nil {
		t.Fatalf("Load() returned an error: %v", err)
	}

	// An empty Role is what an API-key-authenticated Principal
	// carries (see packages/auth-middleware/apikey_authenticator.go —
	// "API keys never carry a human RBAC role"). It must never match
	// any grant.
	if p.Authorize("", modelVersionResource, "read") {
		t.Error(`Authorize("", modelVersionResource, "read") = true, want false`)
	}
}

func TestAuthorize_UnknownRoleOrResourceOrAction_Denied(t *testing.T) {
	p, err := Load()
	if err != nil {
		t.Fatalf("Load() returned an error: %v", err)
	}

	cases := []struct {
		name     string
		role     string
		resource string
		action   string
	}{
		{"unknown role", "superuser", modelVersionResource, "read"},
		{"unknown resource", "owner", "nonexistent_resource", "read"},
		{"unknown action", "owner", modelVersionResource, "execute"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if p.Authorize(tc.role, tc.resource, tc.action) {
				t.Errorf("Authorize(%q, %q, %q) = true, want false", tc.role, tc.resource, tc.action)
			}
		})
	}
}

func TestMustLoad_DoesNotPanicOnValidEmbeddedPolicy(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("MustLoad() panicked on the real embedded policy.yaml: %v", r)
		}
	}()
	_ = MustLoad()
}

// Task 20 (ADR-0009, OD-4 = C): only Owners and Admins may create, verify
// (update) or disable (delete) notification channels; every other role is
// denied every action, and the grants on the six EDD §23 resources are
// unchanged.
func TestAuthorize_NotificationChannel_OwnerAndAdminOnly(t *testing.T) {
	p, err := Load()
	if err != nil {
		t.Fatalf("Load() returned an error: %v", err)
	}
	actions := []string{"create", "read", "update", "delete"}
	for _, role := range []string{"owner", "admin"} {
		for _, a := range actions {
			if !p.Authorize(role, "notification_channel", a) {
				t.Errorf("%s must be allowed to %s notification_channel", role, a)
			}
		}
	}
	for _, role := range []string{"ml_engineer", "viewer", "billing_admin", ""} {
		for _, a := range actions {
			if p.Authorize(role, "notification_channel", a) {
				t.Errorf("%q must be denied %s on notification_channel", role, a)
			}
		}
	}
}

func TestAuthorize_ExistingGrantsUnchangedByTask20(t *testing.T) {
	p, err := Load()
	if err != nil {
		t.Fatalf("Load() returned an error: %v", err)
	}
	crud := []string{"create", "read", "update", "delete"}
	want := map[string]map[string][]string{
		"owner":         {"model/model_version": crud, "baseline": crud, "alert_rule": crud, "api_key": crud, "billing/invoice": crud, "user/role_management": crud},
		"admin":         {"model/model_version": crud, "baseline": crud, "alert_rule": crud, "api_key": crud, "billing/invoice": {"read"}},
		"ml_engineer":   {"model/model_version": crud, "baseline": crud, "alert_rule": crud, "api_key": {"read"}},
		"viewer":        {"model/model_version": {"read"}, "baseline": {"read"}, "alert_rule": {"read"}},
		"billing_admin": {"billing/invoice": crud},
	}
	resources := []string{"model/model_version", "baseline", "alert_rule", "api_key", "billing/invoice", "user/role_management"}
	for role, grants := range want {
		for _, res := range resources {
			allowed := map[string]bool{}
			for _, a := range grants[res] {
				allowed[a] = true
			}
			for _, a := range crud {
				if p.Authorize(role, res, a) != allowed[a] {
					t.Errorf("%s %s %s: got %v, want %v", role, a, res, !allowed[a], allowed[a])
				}
			}
		}
	}
}

// Task 35 (ADR-0025): workspace settings: only the Owner may read and
// update them; nobody may create or delete; every other role is denied.
func TestAuthorize_Tenant_OwnerReadUpdateOnly(t *testing.T) {
	p, err := Load()
	if err != nil {
		t.Fatalf("Load() returned an error: %v", err)
	}
	for _, role := range []string{"owner", "admin", "ml_engineer", "viewer", "billing_admin", ""} {
		for _, a := range []string{"create", "read", "update", "delete"} {
			want := role == "owner" && (a == "read" || a == "update")
			if p.Authorize(role, "tenant", a) != want {
				t.Errorf("%q %s tenant: got %v, want %v", role, a, !want, want)
			}
		}
	}
}

// Task 36 (ADR-0026): the audit log: only the Owner may read it and
// request an export; nobody may update or delete it.
func TestAuthorize_AuditLog_OwnerReadCreateOnly(t *testing.T) {
	p, err := Load()
	if err != nil {
		t.Fatalf("Load() returned an error: %v", err)
	}
	for _, role := range []string{"owner", "admin", "ml_engineer", "viewer", "billing_admin", ""} {
		for _, a := range []string{"create", "read", "update", "delete"} {
			want := role == "owner" && (a == "read" || a == "create")
			if p.Authorize(role, "audit_log", a) != want {
				t.Errorf("%q %s audit_log: got %v, want %v", role, a, !want, want)
			}
		}
	}
}

// Task 43 (ADR-0035): owners and admins change the training setting; whoever
// may see a repair may read it.
func TestAuthorize_TrainingSetting(t *testing.T) {
	p, err := Load()
	if err != nil {
		t.Fatalf("Load() returned an error: %v", err)
	}
	for _, role := range []string{"owner", "admin", "ml_engineer", "viewer", "billing_admin", ""} {
		for _, a := range []string{"create", "read", "update", "delete"} {
			change := role == "owner" || role == "admin"
			want := (a == "read" && (change || role == "ml_engineer" || role == "viewer")) || (a == "update" && change)
			if p.Authorize(role, "training_setting", a) != want {
				t.Errorf("%q %s training_setting: got %v, want %v", role, a, !want, want)
			}
		}
	}
}
