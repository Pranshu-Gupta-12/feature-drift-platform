package main

import (
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"
)

type fakeFileInfo struct{ regular bool }

func (f fakeFileInfo) Name() string { return "drift_bridge.py" }
func (f fakeFileInfo) Size() int64  { return 1 }
func (f fakeFileInfo) Mode() fs.FileMode {
	if f.regular {
		return 0o644
	}
	return fs.ModeDir | 0o755
}
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return !f.regular }
func (f fakeFileInfo) Sys() any           { return nil }

const (
	testPGPassword = "pg-secret-NOT-REAL-7d1f"
	testTSPassword = "ts-secret-NOT-REAL-9c2e"
)

func testEnv(vars map[string]string) envSource {
	return envSource{
		getenv: func(k string) string { return vars[k] },
		lookPath: func(name string) (string, error) {
			if name == "missing-python" {
				return "", errors.New("not found")
			}
			return "/usr/bin/" + name, nil
		},
		stat: func(path string) (os.FileInfo, error) {
			switch path {
			case "nope.py":
				return nil, fs.ErrNotExist
			case "a-directory":
				return fakeFileInfo{regular: false}, nil
			}
			return fakeFileInfo{regular: true}, nil
		},
	}
}

func TestConfig_Defaults(t *testing.T) {
	c, err := loadConfig(testEnv(map[string]string{}))
	if err != nil {
		t.Fatal(err)
	}
	want := config{
		KafkaBootstrapServers: []string{"localhost:9092"},
		KafkaOperationTimeout: 10 * time.Second,
		Postgres:              dbConfig{Host: "localhost", Port: 5432, User: "fddp_stream", DB: "fddp"},
		Timescale:             dbConfig{Host: "localhost", Port: 5433, User: "fddp_metrics_app", DB: "fddp_metrics"},
		WindowGracePeriod:     30 * time.Second,
		DBOperationTimeout:    10 * time.Second,
		BridgePython:          "/usr/bin/python3",
		BridgeScript:          "bridge/drift_bridge.py",
		BridgeRequestTimeout:  60 * time.Second,
		BridgeMaxAttempts:     5,
		MaxBufferedValues:     10_000_000,
	}
	if c.KafkaBootstrapServers[0] != want.KafkaBootstrapServers[0] || len(c.KafkaBootstrapServers) != 1 ||
		c.KafkaOperationTimeout != want.KafkaOperationTimeout || c.Postgres != want.Postgres || c.Timescale != want.Timescale ||
		c.WindowGracePeriod != want.WindowGracePeriod || c.DBOperationTimeout != want.DBOperationTimeout ||
		c.BridgePython != want.BridgePython || c.BridgeScript != want.BridgeScript ||
		c.BridgeRequestTimeout != want.BridgeRequestTimeout || c.BridgeMaxAttempts != want.BridgeMaxAttempts ||
		c.MaxBufferedValues != want.MaxBufferedValues {
		t.Fatalf("defaults = %+v\nwant       %+v", c, want)
	}
}

func TestConfig_Overrides(t *testing.T) {
	c, err := loadConfig(testEnv(map[string]string{
		"KAFKA_BOOTSTRAP_SERVERS":    "kafka:9092, b2:9092",
		"KAFKA_OPERATION_TIMEOUT":    "3s",
		"POSTGRES_HOST":              "pg",
		"POSTGRES_PORT":              "6543",
		"POSTGRES_PASSWORD":          testPGPassword,
		"TIMESCALE_DB":               "metrics",
		"TIMESCALE_PASSWORD":         testTSPassword,
		"WINDOW_GRACE_PERIOD":        "0s",
		"DB_OPERATION_TIMEOUT":       "2s",
		"BRIDGE_PYTHON":              "python3.12",
		"BRIDGE_SCRIPT":              "/opt/bridge.py",
		"BRIDGE_REQUEST_TIMEOUT":     "5s",
		"BRIDGE_MAX_ATTEMPTS":        "3",
		"STREAM_MAX_BUFFERED_VALUES": "1000",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.KafkaBootstrapServers) != 2 || c.KafkaBootstrapServers[1] != "b2:9092" || c.Postgres.Host != "pg" ||
		c.Postgres.Port != 6543 || c.Postgres.Password != testPGPassword || c.Timescale.DB != "metrics" ||
		c.WindowGracePeriod != 0 || c.BridgePython != "/usr/bin/python3.12" || c.BridgeScript != "/opt/bridge.py" ||
		c.BridgeMaxAttempts != 3 || c.MaxBufferedValues != 1000 || c.BridgeRequestTimeout != 5*time.Second {
		t.Fatalf("parsed = %+v", c)
	}
}

func TestConfig_GraceBoundaries(t *testing.T) {
	for _, ok := range []string{"0s", "1ms", "30s", "4m59s"} {
		if _, err := loadConfig(testEnv(map[string]string{"WINDOW_GRACE_PERIOD": ok})); err != nil {
			t.Errorf("grace %s rejected: %v", ok, err)
		}
	}
	for _, bad := range []string{"5m", "6m", "-1s", "30"} {
		if _, err := loadConfig(testEnv(map[string]string{"WINDOW_GRACE_PERIOD": bad})); err == nil {
			t.Errorf("grace %s accepted (valid range is [0s, 5m))", bad)
		}
	}
}

func TestConfig_EveryInvalidValue(t *testing.T) {
	cases := map[string]struct{ key, value, want string }{
		"empty brokers":         {"KAFKA_BOOTSTRAP_SERVERS", " , ", "no brokers"},
		"kafka timeout low":     {"KAFKA_OPERATION_TIMEOUT", "500ms", "KAFKA_OPERATION_TIMEOUT"},
		"kafka timeout high":    {"KAFKA_OPERATION_TIMEOUT", "11m", "KAFKA_OPERATION_TIMEOUT"},
		"kafka timeout garbage": {"KAFKA_OPERATION_TIMEOUT", "soon", "not a duration"},
		"pg port garbage":       {"POSTGRES_PORT", "x", "POSTGRES_PORT"},
		"pg port range":         {"POSTGRES_PORT", "70000", "POSTGRES_PORT"},
		"ts port range":         {"TIMESCALE_PORT", "0", "TIMESCALE_PORT"},
		"db timeout":            {"DB_OPERATION_TIMEOUT", "0s", "DB_OPERATION_TIMEOUT"},
		"bridge timeout":        {"BRIDGE_REQUEST_TIMEOUT", "11m", "BRIDGE_REQUEST_TIMEOUT"},
		"bridge attempts low":   {"BRIDGE_MAX_ATTEMPTS", "0", "BRIDGE_MAX_ATTEMPTS"},
		"bridge attempts high":  {"BRIDGE_MAX_ATTEMPTS", "101", "BRIDGE_MAX_ATTEMPTS"},
		"bridge attempts text":  {"BRIDGE_MAX_ATTEMPTS", "five", "not an integer"},
		"max buffered":          {"STREAM_MAX_BUFFERED_VALUES", "0", "STREAM_MAX_BUFFERED_VALUES"},
		"python missing":        {"BRIDGE_PYTHON", "missing-python", "BRIDGE_PYTHON"},
		"script missing":        {"BRIDGE_SCRIPT", "nope.py", "BRIDGE_SCRIPT"},
		"script is directory":   {"BRIDGE_SCRIPT", "a-directory", "BRIDGE_SCRIPT"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := loadConfig(testEnv(map[string]string{tc.key: tc.value}))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestConfig_MultipleErrorsReportedTogether(t *testing.T) {
	_, err := loadConfig(testEnv(map[string]string{"BRIDGE_MAX_ATTEMPTS": "0", "WINDOW_GRACE_PERIOD": "9m"}))
	if err == nil || !strings.Contains(err.Error(), "BRIDGE_MAX_ATTEMPTS") || !strings.Contains(err.Error(), "WINDOW_GRACE_PERIOD") {
		t.Fatalf("err = %v", err)
	}
}

func TestConfig_SecretsNeverLeak(t *testing.T) {
	vars := map[string]string{
		"POSTGRES_PASSWORD":  testPGPassword,
		"TIMESCALE_PASSWORD": testTSPassword,
		"BRIDGE_PYTHON":      "missing-python", // force a validation error
		"POSTGRES_PORT":      "bad",
	}
	_, err := loadConfig(testEnv(vars))
	if err == nil {
		t.Fatal("expected error")
	}
	delete(vars, "BRIDGE_PYTHON")
	delete(vars, "POSTGRES_PORT")
	c, err2 := loadConfig(testEnv(vars))
	if err2 != nil {
		t.Fatal(err2)
	}
	for _, s := range []string{err.Error(), c.summary(), c.Postgres.describe(), c.Timescale.describe()} {
		if strings.Contains(s, testPGPassword) || strings.Contains(s, testTSPassword) {
			t.Fatalf("secret leaked in %q", s)
		}
	}
}

func TestConfig_ConnStringEscapesCredentials(t *testing.T) {
	d := dbConfig{Host: "db.local", Port: 5433, User: "fddp_metrics_app", Password: "p@ss:w/rd?#%", DB: "fddp_metrics"}
	got := d.connString()
	want := "postgres://fddp_metrics_app:p%40ss%3Aw%2Frd%3F%23%25@db.local:5433/fddp_metrics"
	if got != want {
		t.Fatalf("connString = %q\nwant         %q", got, want)
	}
}
