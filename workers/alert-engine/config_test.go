package main

import (
	"strings"
	"testing"
	"time"
)

func cfgEnv(vars map[string]string) envSource { return func(k string) string { return vars[k] } }

func TestConfig_Defaults(t *testing.T) {
	c, err := loadConfig(cfgEnv(map[string]string{}))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.KafkaBootstrapServers) != 1 || c.KafkaBootstrapServers[0] != "localhost:9092" || c.KafkaOperationTimeout != 10*time.Second ||
		c.Postgres != (dbConfig{Host: "localhost", Port: 5432, User: "fddp_alert_engine", DB: "fddp"}) ||
		c.Relay != (dbConfig{Host: "localhost", Port: 5432, User: relayRole, DB: "fddp"}) ||
		!c.EvaluatorEnabled || !c.RelayEnabled || c.DefaultSuppressionWindow != time.Hour || c.DBOperationTimeout != 10*time.Second ||
		c.MaxPollRecords != 100 || c.RelayPollInterval != time.Second || c.AlertsTopicPartitions != 6 || c.AlertsTopicReplicationFactor != 1 {
		t.Fatalf("defaults = %+v", c)
	}
}

// AE-58: the evaluator and the relay can be enabled separately; at least
// one must be.
func TestConfig_LoopsEnabledSeparately(t *testing.T) {
	for _, c := range []struct {
		ev, rl string
		ok     bool
	}{{"true", "true", true}, {"true", "false", true}, {"false", "true", true}, {"false", "false", false}} {
		cfg, err := loadConfig(cfgEnv(map[string]string{"ALERT_ENGINE_EVALUATOR_ENABLED": c.ev, "ALERT_ENGINE_RELAY_ENABLED": c.rl}))
		if (err == nil) != c.ok {
			t.Fatalf("%s/%s: err = %v", c.ev, c.rl, err)
		}
		if c.ok && (cfg.EvaluatorEnabled != (c.ev == "true") || cfg.RelayEnabled != (c.rl == "true")) {
			t.Fatalf("%s/%s: parsed %+v", c.ev, c.rl, cfg)
		}
	}
	if _, err := loadConfig(cfgEnv(map[string]string{"ALERT_ENGINE_RELAY_ENABLED": "maybe"})); err == nil {
		t.Fatal("non-boolean accepted")
	}
}

// AE-12: the default suppression window uses the Alert Rule Service grammar;
// an invalid value fails start-up.
func TestConfig_DefaultSuppressionWindow(t *testing.T) {
	for raw, want := range map[string]time.Duration{"5m": 5 * time.Minute, "90m": 90 * time.Minute, "168h": 168 * time.Hour, "1h": time.Hour} {
		c, err := loadConfig(cfgEnv(map[string]string{"ALERT_ENGINE_DEFAULT_SUPPRESSION_WINDOW": raw}))
		if err != nil || c.DefaultSuppressionWindow != want {
			t.Fatalf("%s: %v %v", raw, c.DefaultSuppressionWindow, err)
		}
	}
	for _, raw := range []string{"0m", "4m", "7m", "169h", "01h", "1d", "60s", "-1h", "1h30m"} {
		if _, err := loadConfig(cfgEnv(map[string]string{"ALERT_ENGINE_DEFAULT_SUPPRESSION_WINDOW": raw})); err == nil ||
			!strings.Contains(err.Error(), "ALERT_ENGINE_DEFAULT_SUPPRESSION_WINDOW") {
			t.Fatalf("%s accepted (err %v)", raw, err)
		}
	}
}

// AE-46 (config side) / AE-47: credentials never appear in errors or in the
// loggable summary; every problem is reported at once.
func TestConfig_ErrorsAndSummaryAreSecretFree(t *testing.T) {
	const pg, relay = "pg-secret-NOT-REAL-41d", "relay-secret-NOT-REAL-9aa"
	_, err := loadConfig(cfgEnv(map[string]string{
		"POSTGRES_PASSWORD": pg, "ALERT_RELAY_POSTGRES_PASSWORD": relay,
		"POSTGRES_PORT": "99999", "DB_OPERATION_TIMEOUT": "1ms", "ALERT_ENGINE_MAX_POLL_RECORDS": "x",
		"KAFKA_BOOTSTRAP_SERVERS": " , ",
	}))
	if err == nil {
		t.Fatal("invalid configuration accepted")
	}
	for _, want := range []string{"POSTGRES_PORT", "DB_OPERATION_TIMEOUT", "ALERT_ENGINE_MAX_POLL_RECORDS", "KAFKA_BOOTSTRAP_SERVERS"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error does not name %s: %v", want, err)
		}
	}
	c, err := loadConfig(cfgEnv(map[string]string{"POSTGRES_PASSWORD": pg, "ALERT_RELAY_POSTGRES_PASSWORD": relay}))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{err2s(err), c.summary(), c.Postgres.describe(), c.Relay.describe()} {
		if strings.Contains(s, pg) || strings.Contains(s, relay) {
			t.Fatalf("credential leaked: %s", s)
		}
	}
	if !strings.Contains(c.Postgres.connString(), "pg-secret") || !strings.Contains(c.Relay.connString(), "relay-secret") {
		t.Fatal("connection strings must carry the passwords")
	}
}

func err2s(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
