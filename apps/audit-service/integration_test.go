package main

import (
	"context"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
)

func setServiceEnv(t *testing.T, d *testDB, brokers []string, s3URL string) {
	t.Helper()
	for k, v := range map[string]string{
		"POSTGRES_HOST": env("POSTGRES_HOST", "localhost"), "POSTGRES_PORT": env("POSTGRES_PORT", "5432"), "POSTGRES_DB": d.name,
		"AUDIT_RELAY_POSTGRES_PASSWORD": env("AUDIT_TEST_RELAY_PASSWORD", "fddp_audit_relay_local_only"),
		"AUDIT_SINK_POSTGRES_PASSWORD":  env("AUDIT_TEST_WRITER_PASSWORD", "fddp_audit_writer_local_only"),
		"KAFKA_BOOTSTRAP_SERVERS":       strings.Join(brokers, ","), "KAFKA_DELIVERY_TIMEOUT": "2s",
		"S3_ENDPOINT": s3URL, "S3_ACCESS_KEY_ID": testAccessKey, "S3_SECRET_ACCESS_KEY": testSecretKey,
		"AUDIT_RELAY_POLL_INTERVAL": "100ms", "S3_UPLOAD_TIMEOUT": "2s",
	} {
		t.Setenv(k, v)
	}
}

// End-to-end through the real entry point: run() creates the topic and
// the bucket, relays outbox rows written via packages/audit, sinks them
// into audit_log_pointers, and stops cleanly on SIGTERM. Uses kfake and
// the fake S3 server (real Kafka and MinIO are not exercised here).
func TestRun_EndToEnd(t *testing.T) {
	d := needDB(t)
	c, err := kfake.NewCluster(kfake.NumBrokers(1)) // no topics: run() must create audit.events
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	s3 := newFakeS3(t)
	setServiceEnv(t, d, c.ListenAddrs(), s3.srv.URL)

	tenant := seedTenant(t, d)
	sub := "e2e-sub-" + randHex(4)
	userID := seedUser(t, d, tenant, sub)
	ids := []string{produceOutbox(t, d, tenant, oidc(tenant, sub), "trace-e2e"), produceOutbox(t, d, tenant, oidc(tenant, sub), "")}

	done := make(chan error, 1)
	go func() { done <- run() }()
	waitFor(t, "both events stored", 20*time.Second, func() bool { return countPointersForTenant(t, d, tenant) == 2 })

	// One more event while the service is running.
	ids = append(ids, produceOutbox(t, d, tenant, oidc(tenant, sub), ""))
	waitFor(t, "live event stored", 20*time.Second, func() bool { return countPointersForTenant(t, d, tenant) == 3 })

	if err := syscall.Kill(syscall.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run() = %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("run() did not stop on SIGTERM")
	}

	for _, id := range ids {
		st := readOutbox(t, d, id)
		rows := pointersFor(t, d, id)
		if !st.Published || len(rows) != 1 || rows[0].ActorID == nil || *rows[0].ActorID != userID || rows[0].SHA != st.SHA {
			t.Fatalf("event %s: outbox=%+v rows=%+v", id, st, rows)
		}
		obj, ok := s3.object(rows[0].EventRef)
		if !ok || sha256Hex(obj.body) != st.SHA || obj.meta["sha256"] != st.SHA {
			t.Fatalf("object for %s missing or wrong", id)
		}
	}
	// The topic was created with the configured defaults.
	ac, err := kgo.NewClient(kgo.SeedBrokers(c.ListenAddrs()...))
	if err != nil {
		t.Fatal(err)
	}
	defer ac.Close()
	td, err := kadm.NewClient(ac).ListTopics(context.Background(), testTopic)
	if err != nil || len(td[testTopic].Partitions) != defaultPartitions {
		t.Fatalf("topic: %v %v", td, err)
	}
	if s3.authHeaders == 0 {
		t.Fatal("S3 requests were not signed")
	}
}

// Startup failures are fatal, clear, and never contain credentials.
func TestRun_StartupFailures(t *testing.T) {
	d := needDB(t)
	c := newCluster(t)
	s3 := newFakeS3(t)
	check := func(t *testing.T, want string) {
		t.Helper()
		err := run()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("run() = %v, want %q", err, want)
		}
		assertNoSecrets(t, err.Error())
	}
	t.Run("kafka unreachable", func(t *testing.T) {
		setServiceEnv(t, d, []string{"127.0.0.1:1"}, s3.srv.URL)
		check(t, "kafka unreachable")
	})
	t.Run("object storage unavailable", func(t *testing.T) {
		setServiceEnv(t, d, c.ListenAddrs(), s3.srv.URL)
		s3.setDown(true)
		defer s3.setDown(false)
		check(t, "object storage unavailable")
	})
	t.Run("wrong database password", func(t *testing.T) {
		setServiceEnv(t, d, c.ListenAddrs(), s3.srv.URL)
		t.Setenv("AUDIT_SINK_POSTGRES_PASSWORD", "wrong-password-test-only")
		err := run()
		if err == nil || !strings.Contains(err.Error(), "postgres unreachable as role fddp_audit_writer") || strings.Contains(err.Error(), "wrong-password-test-only") {
			t.Fatalf("run() = %v", err)
		}
	})
	t.Run("invalid configuration", func(t *testing.T) {
		setServiceEnv(t, d, c.ListenAddrs(), s3.srv.URL)
		t.Setenv("AUDIT_RELAY_BATCH_SIZE", "0")
		check(t, "invalid configuration")
	})
}
