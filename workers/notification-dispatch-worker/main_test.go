package main

// Worker startup configuration (NS-58–NS-60 for the worker) and process
// behaviour (NS-63): the built binary against kfake (NOT a real broker).

import (
	"bytes"
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/feature-drift-platform/packages/notification-delivery/smtptest"
)

const plantedPW = "planted-worker-db-pw-55"

var plantedKey = base64.StdEncoding.EncodeToString([]byte("abcdefghijklmnopqrstuvwxyz012345"))

func validWorkerEnv(t *testing.T) {
	t.Helper()
	for k, v := range map[string]string{
		"FDDP_ENVIRONMENT": "test", "POSTGRES_PASSWORD": plantedPW, "KAFKA_BOOTSTRAP_SERVERS": "localhost:9092",
		"NOTIFICATION_SECRET_KEYS": "k1:" + plantedKey, "NOTIFICATION_SECRET_ACTIVE_KEY_ID": "k1",
		"SMTP_HOST": "smtp.example.com", "SMTP_FROM": "alerts@example.com", "SMTP_MESSAGE_ID_DOMAIN": "fddp.example.com",
		"SMTP_REQUIRE_STARTTLS": "", "SMTP_USERNAME": "", "SMTP_PASSWORD": "", "NOTIFICATION_EGRESS_TEST_OVERRIDE": "",
		"NOTIFICATION_CLAIM_TTL": "", "NOTIFICATION_WEBHOOK_ALLOWED_PORTS": "",
	} {
		t.Setenv(k, v)
	}
}

func TestWorkerConfig(t *testing.T) {
	validWorkerEnv(t)
	c, err := loadConfig()
	if err != nil || c.ClaimTTL != defaultClaimTTL || c.Keyring.ActiveKeyID() != "k1" {
		t.Fatalf("valid config: %v", err)
	}
	cases := map[string][2]string{
		"no keys":           {"NOTIFICATION_SECRET_KEYS", ""},
		"bad key":           {"NOTIFICATION_SECRET_KEYS", "k1:" + plantedKey[:10]},
		"no active":         {"NOTIFICATION_SECRET_ACTIVE_KEY_ID", ""},
		"no smtp host":      {"SMTP_HOST", ""},
		"bad from":          {"SMTP_FROM", "x"},
		"short claim":       {"NOTIFICATION_CLAIM_TTL", "5s"},
		"long claim":        {"NOTIFICATION_CLAIM_TTL", "11m"},
		"no db password":    {"POSTGRES_PASSWORD", ""},
		"bad override":      {"NOTIFICATION_EGRESS_TEST_OVERRIDE", "yes"},
		"bad port list":     {"NOTIFICATION_WEBHOOK_ALLOWED_PORTS", "0"},
		"bad starttls flag": {"SMTP_REQUIRE_STARTTLS", "off"},
	}
	for name, kv := range cases {
		validWorkerEnv(t)
		t.Setenv(kv[0], kv[1])
		_, err := loadConfig()
		if err == nil {
			t.Fatalf("%s accepted", name)
		}
		if strings.Contains(err.Error(), plantedPW) || strings.Contains(err.Error(), plantedKey[:10]) {
			t.Fatalf("%s: error reveals a value", name)
		}
	}
	for _, envName := range []string{"", "production"} {
		validWorkerEnv(t)
		t.Setenv("FDDP_ENVIRONMENT", envName)
		t.Setenv("SMTP_REQUIRE_STARTTLS", "false")
		if _, err := loadConfig(); err == nil {
			t.Fatalf("NS-59: plaintext SMTP accepted with FDDP_ENVIRONMENT=%q", envName)
		}
		validWorkerEnv(t)
		t.Setenv("FDDP_ENVIRONMENT", envName)
		t.Setenv("NOTIFICATION_EGRESS_TEST_OVERRIDE", "true")
		if _, err := loadConfig(); err == nil {
			t.Fatalf("NS-60: egress override accepted with FDDP_ENVIRONMENT=%q", envName)
		}
	}
}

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

// NS-63: SIGTERM → exit 0; offsets committed only for completed work.
func TestNS63_WorkerSIGTERMExitsZero(t *testing.T) {
	e := newEnv(t)
	ch, _ := e.channel(e.tenant, "email", "sigterm@example.com", true, false)
	d := e.dispatch(e.tenant, ch, "email")
	k := newKafka(t)
	rec := d.record(t, 1, "trace-worker-sigterm")
	k.produce(t, rec)
	// A plaintext responder (no STARTTLS offered): allowed only because
	// FDDP_ENVIRONMENT=test and SMTP_REQUIRE_STARTTLS=false.
	plain, err := smtptest.Start(nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(plain.Close)
	host, port := plain.Addr()
	_, keySpec := testKeyring(t)
	// The dispatch has no secret; any keyring is valid for an email send.
	bin := filepath.Join(t.TempDir(), "notification-dispatch-worker")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	u, pw := appCreds()
	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(), "FDDP_ENVIRONMENT=test",
		"POSTGRES_HOST="+env("POSTGRES_HOST", "localhost"), "POSTGRES_PORT="+env("POSTGRES_PORT", "5432"), "POSTGRES_DB="+pkg.db,
		"POSTGRES_USER="+u, "POSTGRES_PASSWORD="+pw, "KAFKA_BOOTSTRAP_SERVERS="+strings.Join(k.addrs, ","),
		"NOTIFICATION_SECRET_KEYS="+keySpec, "NOTIFICATION_SECRET_ACTIVE_KEY_ID=k1",
		"SMTP_HOST="+host, "SMTP_PORT="+strconv.Itoa(port), "SMTP_FROM=alerts@fddp.example", "SMTP_MESSAGE_ID_DOMAIN=fddp.example",
		"SMTP_REQUIRE_STARTTLS=false")
	logs := &syncBuffer{}
	cmd.Stdout, cmd.Stderr = logs, logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	deadline := time.Now().Add(30 * time.Second)
	for !(e.state(d.nid).status == "delivered" && k.allCommitted(t)) {
		if time.Now().After(deadline) {
			t.Fatalf("not delivered and committed:\n%s", logs.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-exited:
		var ee *exec.ExitError
		if errors.As(err, &ee) || err != nil {
			t.Fatalf("exit: %v\n%s", err, logs.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatal("worker did not exit after SIGTERM")
	}
	out := logs.String()
	for _, want := range []string{`"event":"worker_started"`, `"event":"notification_delivered"`, `"trace_id":"trace-worker-sigterm"`,
		`"event":"shutdown","reason":"signal"`} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %s", want)
		}
	}
	if (pw != "" && strings.Contains(out, pw)) || strings.Contains(out, "sigterm@example.com") {
		t.Fatal("a credential or recipient appears in the worker logs")
	}
	if len(plain.Messages()) != 1 {
		t.Fatalf("messages: %d", len(plain.Messages()))
	}
}

// Startup failures are fatal (exit 1) and non-revealing.
func TestWorkerStartupFailsClosed(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "w")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	cmd := exec.Command(bin)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "POSTGRES_PASSWORD=" + plantedPW, "NOTIFICATION_SECRET_KEYS=bad", "SMTP_REQUIRE_STARTTLS=false"}
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 1 || strings.Contains(string(out), plantedPW) {
		t.Fatalf("want a non-revealing exit 1: %v", err)
	}
	for _, v := range []string{"NOTIFICATION_SECRET_KEYS", "SMTP_HOST"} {
		if !strings.Contains(string(out), v) {
			t.Errorf("startup error does not name %s", v)
		}
	}
}
