package main

// NS-63, NS-64 (service process): the built binary runs the API, router and
// relay against kfake (NOT a real broker), the scratch database and test
// OIDC/SMTP stand-ins; SIGTERM → exit 0 with offsets committed only for
// completed work.

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func buildBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "notification-service")
	out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput()
	if err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	return bin
}

func TestNS63_ServiceSIGTERMExitsZero(t *testing.T) {
	e := newRouterEnv(t)
	e.f.channel(e.keys, typeEmail, "sig@example.com", true, false)
	al := e.f.alert()
	iss := newOIDCIssuer(t)
	smtpSrv, _ := newSMTP(t)
	smtpHost, smtpPort := smtpSrv.Addr()
	_, keySpec := testKeyring(t)
	port := freePort(t)
	u, pw := appCreds()
	bin := buildBinary(t)
	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(),
		"FDDP_ENVIRONMENT=test", "PORT="+strconv.Itoa(port),
		"POSTGRES_HOST="+env("POSTGRES_HOST", "localhost"), "POSTGRES_PORT="+env("POSTGRES_PORT", "5432"), "POSTGRES_DB="+pkg.db,
		"POSTGRES_USER="+u, "POSTGRES_PASSWORD="+pw,
		"NOTIFICATION_RELAY_POSTGRES_USER="+pkg.relayUser, "NOTIFICATION_RELAY_POSTGRES_PASSWORD="+pkg.relayPass,
		"KAFKA_BOOTSTRAP_SERVERS="+strings.Join(e.k.addrs, ","), "NOTIFICATION_RELAY_POLL_INTERVAL=50ms",
		"NOTIFICATION_SECRET_KEYS="+keySpec, "NOTIFICATION_SECRET_ACTIVE_KEY_ID=k1",
		"SMTP_HOST="+smtpHost, "SMTP_PORT="+strconv.Itoa(smtpPort), "SMTP_FROM=alerts@fddp.example", "SMTP_MESSAGE_ID_DOMAIN=fddp.example",
		"SMTP_REQUIRE_STARTTLS=false", "OIDC_ISSUER_URL="+iss.srv.URL, "OIDC_CLIENT_ID="+testClientID)
	logs := &syncBuffer{}
	cmd.Stdout, cmd.Stderr = logs, logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	waitFor(t, "API listening", func() bool {
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/v1/notification-channels", port))
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusUnauthorized
	})
	e.k.produce(t, AlertsTopic, alertSpec{tenant: e.f.tenant, alert: al, trace: "trace-sigterm"}.record(t))
	waitFor(t, "routed and committed", func() bool { return e.dispatches(t, al) == 1 && e.k.allCommitted(t, RouterGroup, AlertsTopic) })
	waitFor(t, "relayed", func() bool {
		return count(t, e.owner, `SELECT count(*) FROM notification_outbox o JOIN notification_dispatches d ON d.id = o.notification_id
			WHERE d.alert_id = $1::uuid AND o.published_at IS NOT NULL`, al) == 1
	})
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-exited:
		var ee *exec.ExitError
		if errors.As(err, &ee) || err != nil {
			t.Fatalf("exit after SIGTERM: %v\n%s", err, logs.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatal("service did not exit after SIGTERM")
	}
	out := logs.String()
	for _, ev := range []string{`"event":"service_started"`, `"event":"topic_created"`, `"event":"notification_routed"`,
		`"event":"dispatch_event_published"`, `"event":"shutdown","reason":"signal"`} {
		if !strings.Contains(out, ev) {
			t.Errorf("log lacks %s", ev)
		}
	}
	if !strings.Contains(out, `"trace_id":"trace-sigterm"`) {
		t.Error("trace id not in the service logs (NS-62)")
	}
	if !e.k.allCommitted(t, RouterGroup, AlertsTopic) {
		t.Fatal("completed work not committed")
	}
	_, pwd := appCreds()
	for _, s := range []string{pwd, pkg.relayPass, keySpec[3:]} {
		if s != "" && strings.Contains(out, s) {
			t.Fatal("a credential appears in the service logs")
		}
	}
}

// Startup failures are fatal (exit 1) and non-revealing.
func TestServiceStartupFailsClosed(t *testing.T) {
	bin := buildBinary(t)
	cmd := exec.Command(bin)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "POSTGRES_PASSWORD=planted-pw-31", "NOTIFICATION_RELAY_POSTGRES_PASSWORD=planted-pw-32",
		"NOTIFICATION_SECRET_KEYS=k1:planted-not-a-key", "NOTIFICATION_SECRET_ACTIVE_KEY_ID=k1", "NOTIFICATION_EGRESS_TEST_OVERRIDE=true"}
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 1 {
		t.Fatalf("want exit 1, got %v", err)
	}
	for _, s := range []string{"planted-pw-31", "planted-pw-32", "planted-not-a-key"} {
		if strings.Contains(string(out), s) {
			t.Fatal("startup error reveals a value")
		}
	}
	for _, v := range []string{"NOTIFICATION_SECRET_KEYS", "SMTP_HOST", "FDDP_ENVIRONMENT=test", "OIDC_ISSUER_URL"} {
		if !strings.Contains(string(out), v) {
			t.Errorf("startup error does not name %s", v)
		}
	}
}
