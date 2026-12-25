package main

import (
	"os"
	"path/filepath"
	"regexp"
	"regexp/syntax"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Local checks of envoy/envoy.yaml (Envoy itself runs only in CI, where
// `envoy --mode validate` and the gateway end-to-end suite exercise it).

type envoyRoute struct {
	Match struct {
		Path      string `yaml:"path"`
		Prefix    string `yaml:"prefix"`
		SafeRegex struct {
			Regex string `yaml:"regex"`
		} `yaml:"safe_regex"`
	} `yaml:"match"`
	Route struct {
		Cluster string `yaml:"cluster"`
	} `yaml:"route"`
	DirectResponse *struct {
		Status int `yaml:"status"`
	} `yaml:"direct_response"`
	ResponseHeadersToAdd []struct {
		Header struct {
			Key   string `yaml:"key"`
			Value string `yaml:"value"`
		} `yaml:"header"`
	} `yaml:"response_headers_to_add"`
}

func loadEnvoy(t *testing.T) (map[string]interface{}, []envoyRoute) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("envoy", "envoy.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]interface{}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	var typed struct {
		StaticResources struct {
			Listeners []struct {
				FilterChains []struct {
					Filters []struct {
						TypedConfig struct {
							RouteConfig struct {
								VirtualHosts []struct {
									Routes []envoyRoute `yaml:"routes"`
								} `yaml:"virtual_hosts"`
							} `yaml:"route_config"`
						} `yaml:"typed_config"`
					} `yaml:"filters"`
				} `yaml:"filter_chains"`
			} `yaml:"listeners"`
		} `yaml:"static_resources"`
	}
	if err := yaml.Unmarshal(raw, &typed); err != nil {
		t.Fatal(err)
	}
	return doc, typed.StaticResources.Listeners[0].FilterChains[0].Filters[0].TypedConfig.RouteConfig.VirtualHosts[0].Routes
}

// envoyCluster returns the cluster Envoy routes path to ("" = no route,
// "direct:<status>" = a direct response), first match wins as in Envoy.
func envoyCluster(t *testing.T, routes []envoyRoute, path string) string {
	t.Helper()
	for _, r := range routes {
		m := false
		switch {
		case r.Match.Path != "":
			m = path == r.Match.Path
		case r.Match.SafeRegex.Regex != "":
			m = regexp.MustCompile(r.Match.SafeRegex.Regex).MatchString(path)
		case r.Match.Prefix != "":
			m = strings.HasPrefix(path, r.Match.Prefix)
		}
		if m {
			if r.DirectResponse != nil {
				return "direct:" + strconv.Itoa(r.DirectResponse.Status)
			}
			return r.Route.Cluster
		}
	}
	return ""
}

// T23: every built operation reaches its own service through Envoy, and no
// route sends a path to a service that does not own it.
func TestEnvoyRoutes_MatchTheRouteTable(t *testing.T) {
	_, routes := loadEnvoy(t)
	fill := strings.NewReplacer("{id}", "6f1c", "{version_id}", "9a2b", "{baseline_id}", "b3", "{rule_id}", "r4", "{feature}", "age", "{job_id}", "j5", "{batch_job_id}", "j6")
	for _, op := range builtOperations {
		path := fill.Replace(op.Pattern)
		if got := envoyCluster(t, routes, path); got != op.Service {
			t.Errorf("%s %s: Envoy routes to %q, want %q", op.Method, path, got, op.Service)
		}
	}
	// Contract-only operations (allowed by the auth service after
	// authentication) get Envoy's own 501; unknown /v1 paths (answered 404
	// by the auth service first) fall to the direct 404. Neither reaches a
	// service. /auth/* goes to the auth service; every other path is the
	// dashboard's static files (Task 24).
	for _, c := range contractOnlyOperations {
		path := fill.Replace(c.Pattern)
		if got := envoyCluster(t, routes, path); got != "direct:501" {
			t.Errorf("%s %s: Envoy routes to %q, want the direct 501", c.Method, path, got)
		}
	}
	for _, p := range []string{"/v1/nope", "/v1", "/v1/", "/v1/models/a/b", "/v1/predictions/x", "/v1/predictions/batch-upload/x/y", "/v1/alerts/a/b", "/v1/api-keys/a/b",
		"/v1/usersx", "/v1/users/a/b", "/v1/reprocess-jobs", "/v1/export", "/v1/internal/tenants/x", "/v1/internal/tenants/x/health", "/v1/internal/tenants/x/suspend", "/v1/models/a/versions/b/reprocess/x",
		"/v1/repairs", "/v1/repairs/a/approve/x", "/v1/training-setting/x"} {
		if got := envoyCluster(t, routes, p); got != "direct:404" {
			t.Errorf("%s: Envoy routes to %q, want the direct 404", p, got)
		}
	}
	for p, want := range map[string]string{
		"/auth/login": "auth_service", "/auth/callback": "auth_service", "/auth/session": "auth_service", "/auth/logout": "auth_service",
		"/": "web-dashboard", "/index.html": "web-dashboard", "/assets/index-1.js": "web-dashboard", "/models": "web-dashboard",
		"/auth": "web-dashboard", "/v1x": "web-dashboard",
	} {
		if got := envoyCluster(t, routes, p); got != want {
			t.Errorf("%s: Envoy routes to %q, want %q", p, got, want)
		}
	}
	// direct responses carry the contract's JSON content type
	for _, r := range routes {
		if r.DirectResponse == nil {
			continue
		}
		ct := ""
		for _, h := range r.ResponseHeadersToAdd {
			if strings.EqualFold(h.Header.Key, "content-type") {
				ct = h.Header.Value
			}
		}
		if ct != "application/json" {
			t.Errorf("direct %d response without content-type application/json", r.DirectResponse.Status)
		}
	}
	// every cluster a route names is defined
	doc, _ := loadEnvoy(t)
	defined := map[string]bool{}
	for _, c := range doc["static_resources"].(map[string]interface{})["clusters"].([]interface{}) {
		defined[c.(map[string]interface{})["name"].(string)] = true
	}
	for _, r := range routes {
		if r.Route.Cluster != "" && !defined[r.Route.Cluster] {
			t.Errorf("route to undefined cluster %q", r.Route.Cluster)
		}
	}
}

// regexInstructions is the size of re compiled by Go's regexp/syntax, a
// close stand-in for RE2's program size (Go's is slightly larger: the r20
// contract-only regex is 237 here, 228 in Envoy).
func regexInstructions(t *testing.T, re string) int {
	t.Helper()
	parsed, err := syntax.Parse(re, syntax.Perl)
	if err != nil {
		t.Fatalf("%s: %v", re, err)
	}
	prog, err := syntax.Compile(parsed.Simplify())
	if err != nil {
		t.Fatalf("%s: %v", re, err)
	}
	return len(prog.Inst)
}

// T23: Envoy refuses to load a regex whose RE2 program is larger than 100
// (its default re2.max_program_size.error_level); run #20 failed on one of
// 228. 80 here leaves a margin for the difference between the two counts.
func TestEnvoyConfig_RegexSize(t *testing.T) {
	const limit = 80
	r20 := "^/v1/(predictions/batch-upload|ground-truth|alerts(/[^/]+)?|users/[^/]+(/role)?|tenant|api-keys(/[^/]+(/rotate)?)?|audit-log|export/audit-log|usage|invoices|models/[^/]+/versions/[^/]+/reprocess|reprocess-jobs/[^/]+|internal/tenants/[^/]+/(health|suspend))$"
	if n := regexInstructions(t, r20); n <= limit {
		t.Fatalf("the regex Envoy refused in run #20 measures %d, not above %d: the check would not catch it", n, limit)
	}
	_, routes := loadEnvoy(t)
	seen := 0
	for _, r := range routes {
		re := r.Match.SafeRegex.Regex
		if re == "" {
			continue
		}
		seen++
		if n := regexInstructions(t, re); n > limit {
			t.Errorf("regex %q measures %d (> %d); Envoy refuses an RE2 program above 100", re, n, limit)
		}
	}
	if seen == 0 {
		t.Fatal("no safe_regex route found")
	}
}

// T24: the dashboard's static files carry the security headers (owner
// decision L5): a policy that allows only this origin's scripts, styles and
// connections (Task 39E: and the upload storage's) and no framing, plus
// nosniff and no referrer. The dashboard
// route is the last one, so it never shadows an API or auth route.
func TestEnvoyConfig_DashboardHeaders(t *testing.T) {
	_, routes := loadEnvoy(t)
	n := 0
	for _, r := range routes {
		if r.Route.Cluster == "web-dashboard" {
			n++
		}
	}
	last := routes[len(routes)-1]
	if n != 1 || last.Route.Cluster != "web-dashboard" || last.Match.Prefix != "/" {
		t.Fatalf("want exactly one dashboard route, the last one, prefix /; got %d", n)
	}
	h := map[string]string{}
	for _, x := range last.ResponseHeadersToAdd {
		h[strings.ToLower(x.Header.Key)] = x.Header.Value
	}
	csp := h["content-security-policy"]
	for _, want := range []string{"default-src 'self'", "script-src 'self'", "style-src 'self'", "connect-src 'self' %ENVIRONMENT(UPLOAD_STORAGE_ORIGIN)%;",
		"object-src 'none'", "base-uri 'none'", "frame-ancestors 'none'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("content-security-policy lacks %q: %q", want, csp)
		}
	}
	for _, banned := range []string{"unsafe-inline", "unsafe-eval", "*", "data:", "http:"} {
		if strings.Contains(csp, banned) {
			t.Errorf("content-security-policy allows %q", banned)
		}
	}
	if h["x-content-type-options"] != "nosniff" || h["x-frame-options"] != "DENY" || h["referrer-policy"] != "no-referrer" {
		t.Errorf("security headers: %v", h)
	}
}

// T23: the safety settings ADR-0013 relies on are present.
func TestEnvoyConfig_Safety(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("envoy", "envoy.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	for _, want := range []string{
		"normalize_path: true",
		"merge_slashes: true",
		"path_with_escaped_slashes_action: REJECT_REQUEST",
		"use_remote_address: true",
		"xff_num_trusted_hops: 0",
		"failure_mode_allow: false",
		"status_on_error: {code: ServiceUnavailable}",
		"path_prefix: " + checkPrefix,
		"- exact: x-api-key",
		"- prefix: x-fddp-",
		"- exact: retry-after",
		"headers_with_underscores_action: REJECT_REQUEST",
		"max_request_bytes: 1048576",
		// Task 24: the session cookie and the CSRF headers reach the auth
		// service; a session's access token may be sent upstream.
		"- exact: cookie",
		"- exact: origin",
		"- exact: sec-fetch-site",
		"allowed_upstream_headers:",
		`path: "%PATH(NQ)%"`, // access log without query strings (sign-in code, state)
		// Task 25: the tenant assertions reach the service.
		"- exact: x-fddp-tenant-assertion",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("envoy.yaml lacks %q", want)
		}
	}
	for _, banned := range []string{"admin:", "failure_mode_allow: true", "%REQ(AUTHORIZATION)%", "%REQ(X-API-KEY)%",
		"%REQ(:PATH)%", "%REQ(COOKIE)%", "%RESP(SET-COOKIE)%", "%REQ(X-FDDP-TENANT-ASSERTION)%"} {
		if strings.Contains(strings.ToUpper(s), strings.ToUpper(banned)) {
			t.Errorf("envoy.yaml contains %q", banned)
		}
	}
	// Filter order: the body limit (413) first, then ext_authz, then the
	// router (r22: the size check no longer waits for the auth call).
	buffer, authz, router := strings.Index(s, "envoy.filters.http.buffer"), strings.Index(s, "envoy.filters.http.ext_authz"), strings.Index(s, "envoy.filters.http.router")
	if buffer < 0 || authz < 0 || router < 0 || !(buffer < authz && authz < router) {
		t.Errorf("filter order: buffer at %d, ext_authz at %d, router at %d; want buffer < ext_authz < router", buffer, authz, router)
	}
}
