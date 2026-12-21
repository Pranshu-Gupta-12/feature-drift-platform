package main

// NS-83.2 support: broker connection failures are logged as
// transient_failure stage:fetch, rate-limited, without broker addresses.
// No PostgreSQL or Kafka broker is needed.

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
)

func TestBrokerConnectLoggerRateLimitsAndRedacts(t *testing.T) {
	var lb logBuffer
	now := time.Unix(1_700_000_000, 0)
	h := newBrokerConnectLogger(newTestLogger(&lb))
	h.now = func() time.Time { return now }
	meta := kgo.BrokerMetadata{NodeID: 1, Host: "kafka.internal.example", Port: 9092}
	dialErr := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: connection refused")}

	h.OnBrokerConnect(meta, time.Millisecond, nil, nil)
	h.OnBrokerConnect(meta, time.Millisecond, nil, context.Canceled)
	if lb.has("transient_failure") {
		t.Fatal("logged a transient_failure for a successful or canceled dial")
	}

	h.OnBrokerConnect(meta, time.Millisecond, nil, dialErr)
	now = now.Add(brokerConnectLogInterval / 2)
	h.OnBrokerConnect(meta, time.Millisecond, nil, dialErr)
	if got := len(lb.lines("transient_failure")); got != 1 {
		t.Fatalf("transient_failure lines inside one interval = %d, want 1", got)
	}
	now = now.Add(brokerConnectLogInterval)
	h.OnBrokerConnect(meta, time.Millisecond, nil, dialErr)

	lines := lb.lines("transient_failure")
	if len(lines) != 2 {
		t.Fatalf("transient_failure lines after the interval = %d, want 2", len(lines))
	}
	for _, l := range lines {
		if l["stage"] != "fetch" || l["error"] != "connection failed" || l["level"] != "WARN" {
			t.Fatalf("unexpected log line: %v", l)
		}
	}
	if out := lb.String(); strings.Contains(out, meta.Host) || strings.Contains(out, "refused") {
		t.Fatalf("log leaks broker address or raw error: %s", out)
	}
}

func TestDialErrorClass(t *testing.T) {
	timeoutErr := &net.OpError{Op: "dial", Net: "tcp", Err: &timeoutError{}}
	for _, c := range []struct {
		err  error
		want string
	}{
		{context.DeadlineExceeded, "timeout"},
		{timeoutErr, "timeout"},
		{errors.New("dial tcp 10.0.0.1:9092: connect: connection refused"), "connection failed"},
	} {
		if got := dialErrorClass(c.err); got != c.want {
			t.Errorf("dialErrorClass(%v) = %q, want %q", c.err, got, c.want)
		}
	}
}

type timeoutError struct{}

func (*timeoutError) Error() string   { return "i/o timeout" }
func (*timeoutError) Timeout() bool   { return true }
func (*timeoutError) Temporary() bool { return true }

// TestBrokerConnectHookFiresOnRealDialFailure checks, against the pinned
// franz-go, that the hook runs when a broker cannot be dialed: the client
// points at a closed local port.
func TestBrokerConnectHookFiresOnRealDialFailure(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	var lb logBuffer
	cl, err := newConsumerClient(config{KafkaBootstrapServers: []string{addr}},
		kgo.WithHooks(newBrokerConnectLogger(newTestLogger(&lb))), kgo.DialTimeout(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := cl.Ping(ctx); err == nil {
		t.Fatal("Ping succeeded against a closed port")
	}

	lines := lb.lines("transient_failure")
	if len(lines) == 0 || lines[0]["stage"] != "fetch" {
		t.Fatalf("no transient_failure stage:fetch logged for a failed dial; log: %s", lb.String())
	}
	if out := lb.String(); strings.Contains(out, addr) || strings.Contains(out, "127.0.0.1") {
		t.Fatalf("log leaks the broker address: %s", out)
	}
}
