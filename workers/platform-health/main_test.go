package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const testToken = "health-shared-secret-0123456789abcdef"

func ask(h http.Handler, method, path, token string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, nil)
	if token != "" {
		r.Header.Set("Authorization", token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// The answer names workspaces, so only the gateway may ask, and only this.
func TestHandler_OnlyTheGateway(t *testing.T) {
	w := newWatcher()
	h := newHandler(testToken, w.latest)
	if got := ask(h, "GET", "/internal/v1/health", "Bearer "+testToken); got.Code != 503 {
		t.Errorf("before the first check: %d, want 503", got.Code)
	}
	w.check(start, goodQueue(), nil, goodTotals(), nil)
	got := ask(h, "GET", "/internal/v1/health", "Bearer "+testToken)
	if got.Code != 200 || got.Header().Get("Content-Type") != "application/json" || !json.Valid(got.Body.Bytes()) {
		t.Errorf("%d %q %s", got.Code, got.Header().Get("Content-Type"), got.Body.String())
	}
	for _, token := range []string{"", testToken, "Bearer ", "Bearer wrong", "Basic " + testToken} {
		if got := ask(h, "GET", "/internal/v1/health", token); got.Code != 401 || strings.Contains(got.Body.String(), "programs") {
			t.Errorf("token %q: %d %s", token, got.Code, got.Body.String())
		}
	}
	for _, r := range [][2]string{{"POST", "/internal/v1/health"}, {"GET", "/"}, {"GET", "/metrics"}, {"GET", "/internal/v1/health/x"}} {
		if got := ask(h, r[0], r[1], "Bearer "+testToken); got.Code != 404 && got.Code != 405 {
			t.Errorf("%s %s: %d", r[0], r[1], got.Code)
		}
	}
}

// The exact names that the page reads.
func TestHandler_Answer(t *testing.T) {
	w := newWatcher()
	q := goodQueue()
	q.Programs[1].Running = false
	for i := 0; i <= 20; i++ { // five minutes, every 15 seconds
		q.Received = int64(100 + i)
		w.check(start.Add(time.Duration(i)*15*time.Second), q, nil, goodTotals(), nil)
	}
	got := strings.TrimSpace(ask(newHandler(testToken, w.latest), "GET", "/internal/v1/health", "Bearer "+testToken).Body.String())
	want := `{"checked_at":"2026-12-25T12:39:00Z",` +
		`"warnings":[{"text":"Alert routing is not running.","since":"2026-12-25T12:34:00Z"}],` +
		`"programs":[{"name":"Drift calculation","running":true,"waiting":7},{"name":"Alert routing","running":false,"waiting":0}],` +
		`"points":[{"at":"2026-12-25T12:34:00Z","received":20,"delay_seconds":90}],` +
		`"late_after_seconds":600}`
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

func TestConfig(t *testing.T) {
	good := map[string]string{"POSTGRES_PASSWORD": "p@ss/word", "INTERNAL_TOKEN": testToken, "KAFKA_BOOTSTRAP_SERVERS": "a:1, b:2",
		"OPERATOR_EMAILS": "", "SITE_URL": "", "POSTGRES_USER": "", "LISTEN_ADDR": "", "HEALTH_REQUIRED_PROGRAMS": ""}
	mail := map[string]string{"OPERATOR_EMAILS": "a@example.test, b@example.test", "SITE_URL": "https://drift.example.test",
		"SMTP_HOST": "mail.example.test", "SMTP_FROM": "health@example.test", "SMTP_MESSAGE_ID_DOMAIN": "example.test"}
	load := func(t *testing.T, sets ...map[string]string) (config, error) {
		for _, set := range append([]map[string]string{good}, sets...) {
			for k, v := range set {
				t.Setenv(k, v)
			}
		}
		return loadConfig()
	}
	c, err := load(t)
	if err != nil || strings.Join(c.Brokers, "|") != "a:1|b:2" || c.Addr != ":8080" || !strings.Contains(c.DSN, "fddp_health:p%40ss%2Fword@") || len(c.Operators) != 0 {
		t.Errorf("%+v, %v", c, err)
	}
	if strings.Join(c.Required, ",") != "drift-stream,archive,alert-engine,notification-router,notification-dispatch" {
		t.Errorf("required: %v", c.Required)
	}
	if c, err := load(t, mail); err != nil || strings.Join(c.Operators, "|") != "a@example.test|b@example.test" || c.SMTP.Host != "mail.example.test" {
		t.Errorf("with e-mail: %+v, %v", c, err)
	}
	for name, bad := range map[string]map[string]string{
		"POSTGRES_PASSWORD": {"POSTGRES_PASSWORD": ""},
		"INTERNAL_TOKEN":    {"INTERNAL_TOKEN": "short"},
		"OPERATOR_EMAILS":   {"OPERATOR_EMAILS": "not an address"},
		"SITE_URL":          {"SITE_URL": "drift.example.test"},
		"SMTP_HOST":         {"SMTP_HOST": ""},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := load(t, mail, bad); err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("%v, want an error about %s", err, name)
			}
		})
	}
	if _, err := newQueueReader([]string{"a:1"}, []string{"drift-stream", "nonsense"}); err == nil || !strings.Contains(err.Error(), "nonsense") {
		t.Errorf("an unknown program: %v", err)
	}
}
