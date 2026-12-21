package main

// Startup configuration (NS-58, NS-59, NS-60) and dispatch payload (NS-61)
// unit tests.

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	eventsv1 "github.com/feature-drift-platform/apps/notification-service/gen/eventsv1"
	delivery "github.com/feature-drift-platform/packages/notification-delivery"
)

const (
	plantedDBPassword    = "planted-db-password-7f3a"
	plantedRelayPassword = "planted-relay-password-91c2"
	plantedSMTPPassword  = "planted-smtp-password-c0d4"
)

var plantedKey = base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))

// validEnv sets a complete, valid configuration (API, router and relay).
func validEnv(t *testing.T) {
	t.Helper()
	for k, v := range map[string]string{
		"FDDP_ENVIRONMENT": "test", "POSTGRES_PASSWORD": plantedDBPassword, "NOTIFICATION_RELAY_POSTGRES_PASSWORD": plantedRelayPassword,
		"KAFKA_BOOTSTRAP_SERVERS": "localhost:9092", "NOTIFICATION_SECRET_KEYS": "k1:" + plantedKey + ",k0:" + plantedKey,
		"NOTIFICATION_SECRET_ACTIVE_KEY_ID": "k1", "SMTP_HOST": "smtp.example.com", "SMTP_PORT": "587", "SMTP_FROM": "alerts@example.com",
		"SMTP_MESSAGE_ID_DOMAIN": "fddp.example.com", "SMTP_USERNAME": "smtp-user", "SMTP_PASSWORD": plantedSMTPPassword,
		"SMTP_REQUIRE_STARTTLS": "", "NOTIFICATION_EGRESS_TEST_OVERRIDE": "", "NOTIFICATION_WEBHOOK_ALLOWED_PORTS": "",
		"OIDC_ISSUER_URL": "https://issuer.example.com", "OIDC_CLIENT_ID": "fddp",
		"NOTIFICATION_API_ENABLED": "", "NOTIFICATION_ROUTER_ENABLED": "", "NOTIFICATION_RELAY_ENABLED": "",
	} {
		t.Setenv(k, v)
	}
}

func assertNonRevealing(t *testing.T, err error) {
	t.Helper()
	for _, v := range []string{plantedDBPassword, plantedRelayPassword, plantedSMTPPassword, plantedKey, "0123456789abcdef"} {
		if strings.Contains(err.Error(), v) {
			t.Fatalf("startup error reveals a secret value: %v", err)
		}
	}
}

func TestConfigValid(t *testing.T) {
	validEnv(t)
	c, err := loadConfig()
	if err != nil {
		t.Fatalf("valid configuration rejected: %v", err)
	}
	if !c.APIEnabled || !c.RouterEnabled || !c.RelayEnabled || c.TopicPartitions != 6 || c.TopicReplication != 1 || c.Keyring.ActiveKeyID() != "k1" {
		t.Fatalf("defaults: %+v", c)
	}
	if strings.Contains(c.DB.String(), plantedDBPassword) || strings.Contains(c.RelayDB.String(), plantedRelayPassword) {
		t.Fatal("dbConfig.String reveals the password")
	}
}

// NS-58: missing or malformed keyring → startup fails non-revealingly; a
// non-active listed key still decrypts.
func TestNS58_Keyring(t *testing.T) {
	cases := map[string][2]string{
		"missing keys":      {"", "k1"},
		"missing active":    {"k1:" + plantedKey, ""},
		"active not listed": {"k1:" + plantedKey, "k9"},
		"short key":         {"k1:" + base64.StdEncoding.EncodeToString([]byte("short")), "k1"},
		"not base64":        {"k1:!!!" + plantedKey, "k1"},
		"no id":             {":" + plantedKey, "k1"},
		"duplicate id":      {"k1:" + plantedKey + ",k1:" + plantedKey, "k1"},
		"bad id characters": {"k 1:" + plantedKey, "k 1"},
	}
	for name, kv := range cases {
		t.Run(name, func(t *testing.T) {
			validEnv(t)
			t.Setenv("NOTIFICATION_SECRET_KEYS", kv[0])
			t.Setenv("NOTIFICATION_SECRET_ACTIVE_KEY_ID", kv[1])
			_, err := loadConfig()
			if err == nil || !strings.Contains(err.Error(), "NOTIFICATION_SECRET_KEYS") {
				t.Fatalf("want a keyring startup error, got %v", err)
			}
			assertNonRevealing(t, err)
		})
	}
	// Rotation: a secret sealed under k0 still opens after k1 became active.
	old, err := delivery.ParseKeyring("k0:"+plantedKey, "k0")
	if err != nil {
		t.Fatal(err)
	}
	tenant, ch := uuid4(), uuid4()
	ct, kid, err := old.Seal(tenant, ch, []byte("whsec_x"))
	if err != nil {
		t.Fatal(err)
	}
	validEnv(t)
	c, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if pt, err := c.Keyring.Open(kid, ct, tenant, ch); err != nil || string(pt) != "whsec_x" {
		t.Fatal("a non-active listed key must still decrypt")
	}
	if _, err := c.Keyring.Open("k7", ct, tenant, ch); err == nil {
		t.Fatal("an unknown key id must fail closed")
	}
}

// NS-59: missing or invalid SMTP configuration → startup fails
// non-revealingly; SMTP_REQUIRE_STARTTLS=false is refused unless
// FDDP_ENVIRONMENT=test.
func TestNS59_SMTPConfig(t *testing.T) {
	cases := map[string][2]string{
		"no host":           {"SMTP_HOST", ""},
		"bad port":          {"SMTP_PORT", "70000"},
		"port not number":   {"SMTP_PORT", "smtp"},
		"no from":           {"SMTP_FROM", ""},
		"bad from":          {"SMTP_FROM", "Alerts <a@example.com>"},
		"no message domain": {"SMTP_MESSAGE_ID_DOMAIN", ""},
		"user without pass": {"SMTP_PASSWORD", ""},
		"bad starttls":      {"SMTP_REQUIRE_STARTTLS", "maybe"},
	}
	for name, kv := range cases {
		t.Run(name, func(t *testing.T) {
			validEnv(t)
			t.Setenv(kv[0], kv[1])
			_, err := loadConfig()
			if err == nil || !strings.Contains(err.Error(), "SMTP") {
				t.Fatalf("want an SMTP startup error, got %v", err)
			}
			assertNonRevealing(t, err)
		})
	}
	for _, envName := range []string{"", "production", "staging", "TEST", "dev"} {
		validEnv(t)
		t.Setenv("FDDP_ENVIRONMENT", envName)
		t.Setenv("SMTP_REQUIRE_STARTTLS", "false")
		if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "SMTP_REQUIRE_STARTTLS") {
			t.Fatalf("FDDP_ENVIRONMENT=%q: plaintext SMTP accepted (%v)", envName, err)
		}
	}
	validEnv(t)
	t.Setenv("SMTP_REQUIRE_STARTTLS", "false")
	if _, err := loadConfig(); err != nil {
		t.Fatalf("plaintext SMTP refused in the test environment: %v", err)
	}
}

// NS-60: the egress test override is honoured only with
// FDDP_ENVIRONMENT=test; otherwise startup fails.
func TestNS60_EgressOverride(t *testing.T) {
	for _, envName := range []string{"", "production", "Test", "testing"} {
		validEnv(t)
		t.Setenv("FDDP_ENVIRONMENT", envName)
		t.Setenv("NOTIFICATION_EGRESS_TEST_OVERRIDE", "true")
		if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "FDDP_ENVIRONMENT=test") {
			t.Fatalf("FDDP_ENVIRONMENT=%q: override accepted (%v)", envName, err)
		}
	}
	validEnv(t)
	t.Setenv("NOTIFICATION_EGRESS_TEST_OVERRIDE", "true")
	c, err := loadConfig()
	if err != nil || !c.Egress.TestOverride {
		t.Fatalf("override in the test environment: %v", err)
	}
	validEnv(t)
	t.Setenv("NOTIFICATION_WEBHOOK_ALLOWED_PORTS", "443,abc")
	if _, err := loadConfig(); err == nil {
		t.Fatal("invalid port allowlist accepted")
	}
}

func TestConfigComponentRequirements(t *testing.T) {
	validEnv(t)
	t.Setenv("NOTIFICATION_RELAY_POSTGRES_PASSWORD", "")
	if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "NOTIFICATION_RELAY_POSTGRES_PASSWORD") {
		t.Fatal("relay without credentials accepted")
	}
	validEnv(t)
	for _, k := range []string{"NOTIFICATION_API_ENABLED", "NOTIFICATION_ROUTER_ENABLED", "NOTIFICATION_RELAY_ENABLED"} {
		t.Setenv(k, "false")
	}
	if _, err := loadConfig(); err == nil {
		t.Fatal("no component enabled accepted")
	}
	// The router alone needs neither keys nor SMTP nor OIDC.
	validEnv(t)
	t.Setenv("NOTIFICATION_API_ENABLED", "false")
	t.Setenv("NOTIFICATION_SECRET_KEYS", "")
	t.Setenv("SMTP_HOST", "")
	t.Setenv("OIDC_ISSUER_URL", "")
	if _, err := loadConfig(); err != nil {
		t.Fatalf("router/relay-only configuration: %v", err)
	}
}

// NS-61: NotificationDispatchEvent payloads carry ids only.
func TestNS61_DispatchPayloadIDsOnly(t *testing.T) {
	tenant, nid, al, ch := uuid4(), uuid4(), uuid4(), uuid4()
	eid, payload, err := dispatchPayload(tenant, "trace-1", nid, al, ch, typeWebhook, 3, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var ev eventsv1.NotificationDispatchEvent
	if err := proto.Unmarshal(payload, &ev); err != nil {
		t.Fatal(err)
	}
	if eid != delivery.DispatchEventID(nid, 3) || ev.GetMetadata().GetEventId() != eid || ev.GetAttemptNumber() != 3 ||
		ev.GetChannelType() != eventsv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK {
		t.Fatal("payload fields")
	}
	// Every string field anywhere in the message is an id (or the trace id).
	var walk func(m protoreflect.Message)
	walk = func(m protoreflect.Message) {
		m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
			switch {
			case fd.Kind() == protoreflect.MessageKind:
				walk(v.Message())
			case fd.Kind() == protoreflect.StringKind:
				if s := v.String(); !delivery.IsUUID(s) && fd.Name() != "trace_id" {
					t.Errorf("field %s carries a non-id string", fd.Name())
				}
			}
			return true
		})
	}
	walk(ev.ProtoReflect())
	if len(payload) > 512 {
		t.Fatalf("payload unexpectedly large: %d bytes", len(payload))
	}
}
