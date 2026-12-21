package main

import (
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func envMap(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func validEnv() map[string]string {
	return map[string]string{
		"AUDIT_RELAY_POSTGRES_PASSWORD": "relay-pw-test-only",
		"AUDIT_SINK_POSTGRES_PASSWORD":  "writer-pw-test-only",
		"S3_ACCESS_KEY_ID":              testAccessKey,
		"S3_SECRET_ACCESS_KEY":          testSecretKey,
	}
}

func TestLoadConfig_Defaults(t *testing.T) {
	c, err := loadConfig(envMap(validEnv()))
	if err != nil {
		t.Fatal(err)
	}
	if !c.RelayEnabled || !c.SinkEnabled || c.Topic != "audit.events" || c.Bucket != "fddp-audit" ||
		c.Partitions != 6 || c.ReplicationFactor != 1 || c.DeliveryTimeout != 10*time.Second ||
		c.RelayBatchSize != 100 || c.RelayPollInterval != time.Second || !c.ForcePathStyle ||
		c.RelayDB.User != "fddp_audit_relay" || c.SinkDB.User != "fddp_audit_writer" ||
		c.RelayDB.Host != "localhost" || c.RelayDB.Port != "5432" || c.RelayDB.Database != "fddp" ||
		strings.Join(c.KafkaBootstrapServers, ",") != "localhost:9092" || c.S3Endpoint != "" {
		t.Fatalf("defaults: %+v", c)
	}
}

func TestLoadConfig_Overrides(t *testing.T) {
	e := validEnv()
	for k, v := range map[string]string{
		"AUDIT_TOPIC": "audit.events.v2", "AUDIT_BUCKET": "my-audit", "KAFKA_BOOTSTRAP_SERVERS": "a:1, b:2",
		"S3_ENDPOINT": "http://minio:9000/", "S3_FORCE_PATH_STYLE": "false", "AUDIT_RELAY_BATCH_SIZE": "7",
		"AUDIT_RELAY_POLL_INTERVAL": "250ms", "POSTGRES_HOST": "db", "POSTGRES_PORT": "6543", "POSTGRES_DB": "x",
		"POSTGRES_SSLMODE": "require", "AUDIT_TOPIC_PARTITIONS": "12", "AUDIT_TOPIC_REPLICATION_FACTOR": "3",
	} {
		e[k] = v
	}
	c, err := loadConfig(envMap(e))
	if err != nil {
		t.Fatal(err)
	}
	if c.Topic != "audit.events.v2" || c.Bucket != "my-audit" || len(c.KafkaBootstrapServers) != 2 ||
		c.S3Endpoint != "http://minio:9000" || c.ForcePathStyle || c.RelayBatchSize != 7 ||
		c.RelayPollInterval != 250*time.Millisecond || c.SinkDB.Host != "db" || c.SinkDB.Port != "6543" ||
		c.SinkDB.SSLMode != "require" || c.Partitions != 12 || c.ReplicationFactor != 3 {
		t.Fatalf("overrides: %+v", c)
	}
}

func TestLoadConfig_Invalid(t *testing.T) {
	cases := map[string]map[string]string{
		"both disabled":       {"AUDIT_RELAY_ENABLED": "false", "AUDIT_SINK_ENABLED": "false"},
		"bad bool":            {"AUDIT_SINK_ENABLED": "maybe"},
		"bad topic":           {"AUDIT_TOPIC": "audit events"},
		"bad bucket":          {"AUDIT_BUCKET": "Bad_Bucket"},
		"ip bucket":           {"AUDIT_BUCKET": "10.0.0.1"},
		"batch zero":          {"AUDIT_RELAY_BATCH_SIZE": "0"},
		"batch huge":          {"AUDIT_RELAY_BATCH_SIZE": "100000"},
		"poll tiny":           {"AUDIT_RELAY_POLL_INTERVAL": "1ms"},
		"poll text":           {"AUDIT_RELAY_POLL_INTERVAL": "soon"},
		"endpoint userinfo":   {"S3_ENDPOINT": "http://user:pw@minio:9000"},
		"endpoint path":       {"S3_ENDPOINT": "http://minio:9000/bucket"},
		"endpoint scheme":     {"S3_ENDPOINT": "ftp://minio"},
		"port":                {"POSTGRES_PORT": "99999"},
		"sslmode":             {"POSTGRES_SSLMODE": "sometimes"},
		"role name":           {"AUDIT_RELAY_POSTGRES_USER": "Robert'); DROP"},
		"missing relay pw":    {"AUDIT_RELAY_POSTGRES_PASSWORD": ""},
		"missing writer pw":   {"AUDIT_SINK_POSTGRES_PASSWORD": ""},
		"missing access key":  {"S3_ACCESS_KEY_ID": ""},
		"missing secret":      {"S3_SECRET_ACCESS_KEY": ""},
		"no brokers":          {"KAFKA_BOOTSTRAP_SERVERS": " , "},
		"partitions":          {"AUDIT_TOPIC_PARTITIONS": "0"},
		"replication":         {"AUDIT_TOPIC_REPLICATION_FACTOR": "x"},
		"delivery timeout":    {"KAFKA_DELIVERY_TIMEOUT": "1h"},
		"database name slash": {"POSTGRES_DB": "a/b"},
	}
	for name, over := range cases {
		t.Run(name, func(t *testing.T) {
			e := validEnv()
			for k, v := range over {
				e[k] = v
			}
			_, err := loadConfig(envMap(e))
			if err == nil {
				t.Fatal("accepted invalid configuration")
			}
			for _, secret := range []string{testSecretKey, "relay-pw-test-only", "writer-pw-test-only", "pw@"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("error leaks a credential: %v", err)
				}
			}
		})
	}
}

// Only the enabled loop's credentials are required.
func TestLoadConfig_PerLoopRequirements(t *testing.T) {
	sinkOnly := map[string]string{"AUDIT_RELAY_ENABLED": "false", "AUDIT_SINK_POSTGRES_PASSWORD": "w"}
	if _, err := loadConfig(envMap(sinkOnly)); err != nil {
		t.Fatalf("sink-only needs no relay or S3 credentials: %v", err)
	}
	relayOnly := map[string]string{"AUDIT_SINK_ENABLED": "false", "AUDIT_RELAY_POSTGRES_PASSWORD": "r",
		"S3_ACCESS_KEY_ID": "a", "S3_SECRET_ACCESS_KEY": "s"}
	if _, err := loadConfig(envMap(relayOnly)); err != nil {
		t.Fatalf("relay-only needs no writer credentials: %v", err)
	}
}

func TestConfigSummaryHasNoSecrets(t *testing.T) {
	c, err := loadConfig(envMap(validEnv()))
	if err != nil {
		t.Fatal(err)
	}
	s := c.summary()
	for _, secret := range []string{testSecretKey, testAccessKey, "relay-pw-test-only", "writer-pw-test-only"} {
		if strings.Contains(s, secret) {
			t.Fatalf("summary leaks %q: %s", secret, s)
		}
	}
	if !strings.Contains(s, "group=audit") || !strings.Contains(s, "relay_user=fddp_audit_relay") {
		t.Fatalf("summary: %s", s)
	}
	if d := c.RelayDB.dsn(); !strings.Contains(d, "relay-pw-test-only") || !strings.HasPrefix(d, "postgres://fddp_audit_relay:") {
		t.Fatal("dsn() must carry the credential to pgx")
	}
}

func TestObjectKey(t *testing.T) {
	ts := time.Date(2026, 1, 2, 23, 30, 0, 0, time.FixedZone("x", -3*3600)) // 2026-01-03 UTC
	got := objectKey("11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222", ts)
	want := "audit/11111111-1111-4111-8111-111111111111/2026/01/03/22222222-2222-4222-8222-222222222222.json"
	if got != want {
		t.Fatalf("objectKey = %s", got)
	}
}

func TestErrorClass(t *testing.T) {
	long := strings.Repeat("é", 400)
	got := errorClass(errors.New("line1\nline2\t\x00 " + long + "\xff"))
	if strings.ContainsAny(got, "\n\t\x00") || !utf8.ValidString(got) || len(got) > sanitisedErrorMaxLength+len("…") || !strings.HasPrefix(got, "line1 line2") {
		t.Fatalf("errorClass = %q (%d bytes)", got, len(got))
	}
	if errorClass(nil) != "" {
		t.Fatal("nil error")
	}
}
