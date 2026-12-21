package main

// Local end-to-end chain (supplementary evidence for NS-21/NS-33/NS-39/
// NS-45/NS-62): alerts.triggered → router → outbox → relay →
// notifications.dispatch → the built dispatch-worker binary → webhook and
// email. Kafka is kfake, the receiver is httptest TLS and SMTP is smtptest:
// this is NOT the real-infrastructure evidence NS-81–NS-85 require.

import (
	"context"
	"encoding/pem"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	delivery "github.com/feature-drift-platform/packages/notification-delivery"
	"github.com/feature-drift-platform/packages/notification-delivery/smtptest"
)

func TestLocalEndToEndChain(t *testing.T) {
	e := newRouterEnv(t)
	rcv := newReceiver(t)
	plain, err := smtptest.Start(nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(plain.Close)
	keys, keySpec := testKeyring(t)
	e.keys = keys
	hook, secret := e.f.channel(keys, typeWebhook, rcv.url("/e2e"), true, false)
	e.f.channel(keys, typeEmail, "e2e@example.com", true, false)
	al := e.f.alert()

	// Router and relay in-process.
	mustExec(t, e.owner, `UPDATE notification_outbox SET published_at = now() WHERE published_at IS NULL AND quarantined_at IS NULL`)
	e.k.startRouter(t, e.router, nil, nil)
	prod, err := newProducerClient(config{KafkaBootstrapServers: e.k.addrs, KafkaOperationTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer prod.Close()
	if _, err := ensureDispatchTopic(context.Background(), prod, newTestLogger(&logBuffer{}), 6, 1); err != nil {
		t.Fatal(err)
	}
	rl := &relay{db: relayPoolT(t), prod: kgoProducer{cl: prod}, log: newTestLogger(&logBuffer{}), interval: 20 * time.Millisecond,
		timeout: 5 * time.Second, dbTO: 5 * time.Second, maxIdle: 100 * time.Millisecond}
	rctx, rcancel := context.WithCancel(context.Background())
	relayDone := make(chan error, 1)
	go func() { relayDone <- rl.run(rctx) }()
	t.Cleanup(func() { rcancel(); <-relayDone })

	// The worker binary trusts the receiver through SSL_CERT_FILE (its
	// webhook client uses the system pool; no test-only trust code path).
	certFile := filepath.Join(t.TempDir(), "receiver.pem")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rcv.srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "notification-dispatch-worker")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Dir = filepath.Join(repoRootDir(), "workers", "notification-dispatch-worker")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build worker: %v\n%s", err, out)
	}
	smtpHost, smtpPort := plain.Addr()
	u, pw := workerCreds()
	worker := exec.Command(bin)
	worker.Env = append(os.Environ(), "FDDP_ENVIRONMENT=test", "SSL_CERT_FILE="+certFile, "NOTIFICATION_EGRESS_TEST_OVERRIDE=true",
		"POSTGRES_HOST="+env("POSTGRES_HOST", "localhost"), "POSTGRES_PORT="+env("POSTGRES_PORT", "5432"), "POSTGRES_DB="+pkg.db,
		"POSTGRES_USER="+u, "POSTGRES_PASSWORD="+pw, "KAFKA_BOOTSTRAP_SERVERS="+strings.Join(e.k.addrs, ","),
		"NOTIFICATION_SECRET_KEYS="+keySpec, "NOTIFICATION_SECRET_ACTIVE_KEY_ID=k1",
		"SMTP_HOST="+smtpHost, "SMTP_PORT="+strconv.Itoa(smtpPort), "SMTP_FROM=alerts@fddp.example", "SMTP_MESSAGE_ID_DOMAIN=fddp.example",
		"SMTP_REQUIRE_STARTTLS=false")
	wlogs := &syncBuffer{}
	worker.Stdout, worker.Stderr = wlogs, wlogs
	if err := worker.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = worker.Process.Kill(); _, _ = worker.Process.Wait() })

	e.k.produce(t, AlertsTopic, alertSpec{tenant: e.f.tenant, alert: al, trace: "trace-e2e-0042"}.record(t))
	deadline := time.Now().Add(45 * time.Second)
	for count(t, e.owner, `SELECT count(*) FROM notification_dispatches WHERE alert_id = $1::uuid AND status = 'delivered'`, al) != 2 {
		if time.Now().After(deadline) {
			t.Fatalf("chain did not deliver both notifications; worker logs:\n%s", wlogs.String())
		}
		time.Sleep(100 * time.Millisecond)
	}
	reqs := rcv.requests()
	if len(reqs) != 1 {
		t.Fatalf("webhook requests: %d", len(reqs))
	}
	h := reqs[0].Header
	if h.Get(delivery.HeaderTraceID) != "trace-e2e-0042" || h.Get(delivery.HeaderNotificationID) == "" ||
		!delivery.VerifySignature(h.Get(delivery.HeaderSignature), []byte(secret), reqs[0].Body, time.Now(), delivery.SignatureTolerance) {
		t.Fatal("webhook delivery: trace id, idempotency key or signature wrong")
	}
	if h.Get(delivery.HeaderNotificationID) != delivery.NotificationID(h.Get(delivery.HeaderEventID), hook) {
		t.Fatal("notification id is not UUIDv5(alert event, channel)")
	}
	msgs := plain.Messages()
	if len(msgs) != 1 || msgs[0].To[0] != "e2e@example.com" {
		t.Fatalf("email: %+v", msgs)
	}
	if !strings.Contains(wlogs.String(), `"trace_id":"trace-e2e-0042"`) {
		t.Fatal("trace id not in the worker logs")
	}
}
