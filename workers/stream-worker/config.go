package main

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Fixed by the architecture (EDD §17.2, §14, §15.3; ADR-0003) — not
// configurable.
const (
	PredictionsRawTopic = "predictions.raw"
	ConsumerGroup       = "drift-stream"
	WindowLength        = 5 * time.Minute
	ComputedBy          = "stream"
	ShutdownTimeout     = 30 * time.Second

	// MaxFeatureWindowValues mirrors the frozen drift engine's default
	// DetectorConfig().max_window_values (packages/drift-engine, Task 15).
	// A window holding more values than this for any one feature cannot be
	// computed by the engine and is SKIPPED (R4) instead of being sent.
	MaxFeatureWindowValues = 1_000_000

	// tickInterval bounds how long a window may wait past its close time
	// before the close check sees it (the contract requires <= ~1s).
	tickInterval = time.Second
	// bridgeStartupTimeout bounds the Python bridge handshake (importing
	// NumPy/SciPy takes a few seconds on a cold start).
	bridgeStartupTimeout = 30 * time.Second
	// flushBudget bounds how long one loop iteration spends flushing, so
	// polling (and heartbeating rebalances) never stalls behind a large
	// batch of closing windows. Remaining windows flush on the next tick.
	flushBudget = 5 * time.Second
)

// dbConfig describes one PostgreSQL-protocol database. Password is a
// credential: it is never logged and never included in errors.
type dbConfig struct {
	Host     string
	Port     int
	User     string
	Password string
	DB       string
}

// connString builds a URL with every component escaped, so passwords
// containing reserved characters work and nothing is string-concatenated.
func (d dbConfig) connString() string {
	u := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(d.User, d.Password),
		Host:   net.JoinHostPort(d.Host, strconv.Itoa(d.Port)),
		Path:   "/" + d.DB,
	}
	return u.String()
}

// describe is the only loggable form of a dbConfig (no password).
func (d dbConfig) describe() string {
	return fmt.Sprintf("host=%s port=%d db=%s user=%s", d.Host, d.Port, d.DB, d.User)
}

// config is the validated worker configuration.
type config struct {
	KafkaBootstrapServers []string
	KafkaOperationTimeout time.Duration
	Postgres              dbConfig // OLTP — baselines (read-only, fddp_stream)
	Timescale             dbConfig // TSDB — drift_metrics (fddp_metrics_app)
	WindowGracePeriod     time.Duration
	DBOperationTimeout    time.Duration
	BridgePython          string
	BridgeScript          string
	BridgeRequestTimeout  time.Duration
	BridgeMaxAttempts     int
	MaxBufferedValues     int64

	// Measurement-event publication (Task 19, ADR-0008): each produce of
	// one chunk is bounded by PublishTimeout; drift.metrics.computed is
	// created with these settings when missing (never reconfigured).
	PublishTimeout                time.Duration
	MetricsTopicPartitions        int32
	MetricsTopicReplicationFactor int16
}

// envSource abstracts the process environment and filesystem checks so
// validation is testable.
type envSource struct {
	getenv   func(string) string
	lookPath func(string) (string, error)
	stat     func(string) (os.FileInfo, error)
}

func osEnv() envSource {
	return envSource{getenv: os.Getenv, lookPath: exec.LookPath, stat: os.Stat}
}

// loadConfig reads and validates the configuration, reporting every
// problem at once. Error messages name variables and ranges but never
// include credential values.
func loadConfig(env envSource) (config, error) {
	var errs []error
	get := func(k, def string) string {
		if v := strings.TrimSpace(env.getenv(k)); v != "" {
			return v
		}
		return def
	}
	dur := func(k string, def, lo, hi time.Duration, hiInclusive bool) time.Duration {
		raw := get(k, "")
		if raw == "" {
			return def
		}
		d, err := time.ParseDuration(raw)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %q is not a duration (e.g. 30s, 5m)", k, raw))
			return def
		}
		if d < lo || d > hi || (!hiInclusive && d == hi) {
			bracket := "]"
			if !hiInclusive {
				bracket = ")"
			}
			errs = append(errs, fmt.Errorf("%s: %s is out of range [%s, %s%s", k, d, lo, hi, bracket))
		}
		return d
	}
	integer := func(k string, def, lo, hi int64) int64 {
		raw := get(k, "")
		if raw == "" {
			return def
		}
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %q is not an integer", k, raw))
			return def
		}
		if n < lo || n > hi {
			errs = append(errs, fmt.Errorf("%s: %d is out of range [%d, %d]", k, n, lo, hi))
		}
		return n
	}
	nonEmpty := func(k, def string) string {
		v := get(k, def)
		if v == "" {
			errs = append(errs, fmt.Errorf("%s: must not be empty", k))
		}
		return v
	}
	db := func(prefix string, defHost, defPort, defUser, defDB string) dbConfig {
		port := integer(prefix+"_PORT", mustAtoi(defPort), 1, 65535)
		return dbConfig{
			Host: nonEmpty(prefix+"_HOST", defHost),
			Port: int(port),
			User: nonEmpty(prefix+"_USER", defUser),
			// Passwords are passed through untouched (an empty password is
			// allowed, as in Tasks 11–14) and never echoed.
			Password: env.getenv(prefix + "_PASSWORD"),
			DB:       nonEmpty(prefix+"_DB", defDB),
		}
	}

	c := config{
		KafkaOperationTimeout: dur("KAFKA_OPERATION_TIMEOUT", 10*time.Second, time.Second, 10*time.Minute, true),
		Postgres:              db("POSTGRES", "localhost", "5432", "fddp_stream", "fddp"),
		Timescale:             db("TIMESCALE", "localhost", "5433", "fddp_metrics_app", "fddp_metrics"),
		WindowGracePeriod:     dur("WINDOW_GRACE_PERIOD", 30*time.Second, 0, WindowLength, false),
		DBOperationTimeout:    dur("DB_OPERATION_TIMEOUT", 10*time.Second, time.Second, 10*time.Minute, true),
		BridgePython:          get("BRIDGE_PYTHON", "python3"),
		BridgeScript:          get("BRIDGE_SCRIPT", "bridge/drift_bridge.py"),
		BridgeRequestTimeout:  dur("BRIDGE_REQUEST_TIMEOUT", 60*time.Second, time.Second, 10*time.Minute, true),
		BridgeMaxAttempts:     int(integer("BRIDGE_MAX_ATTEMPTS", 5, 1, 100)),
		MaxBufferedValues:     integer("STREAM_MAX_BUFFERED_VALUES", 10_000_000, 1, 1<<62),

		PublishTimeout:                dur("PUBLISH_TIMEOUT", 10*time.Second, time.Second, 10*time.Minute, true),
		MetricsTopicPartitions:        int32(integer("DRIFT_METRICS_TOPIC_PARTITIONS", 6, 1, 1000)),
		MetricsTopicReplicationFactor: int16(integer("DRIFT_METRICS_TOPIC_REPLICATION_FACTOR", 1, 1, 32)),
	}

	for _, b := range strings.Split(get("KAFKA_BOOTSTRAP_SERVERS", "localhost:9092"), ",") {
		if b = strings.TrimSpace(b); b != "" {
			c.KafkaBootstrapServers = append(c.KafkaBootstrapServers, b)
		}
	}
	if len(c.KafkaBootstrapServers) == 0 {
		errs = append(errs, errors.New("KAFKA_BOOTSTRAP_SERVERS: no brokers given"))
	}

	if path, err := env.lookPath(c.BridgePython); err != nil {
		errs = append(errs, fmt.Errorf("BRIDGE_PYTHON: %q is not an executable on PATH", c.BridgePython))
	} else {
		c.BridgePython = path
	}
	if fi, err := env.stat(c.BridgeScript); err != nil || !fi.Mode().IsRegular() {
		errs = append(errs, fmt.Errorf("BRIDGE_SCRIPT: %q is not a readable file", c.BridgeScript))
	}

	if len(errs) > 0 {
		return config{}, fmt.Errorf("stream-worker: invalid configuration: %w", errors.Join(errs...))
	}
	return c, nil
}

func mustAtoi(s string) int64 {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		panic(err) // only called with literal defaults
	}
	return n
}

// summary is the only form of the configuration that may be logged.
func (c config) summary() string {
	return fmt.Sprintf(
		"topic=%s group=%s brokers=%s postgres=[%s] timescale=[%s] window=%s grace=%s bridge_python=%s bridge_script=%s bridge_timeout=%s bridge_max_attempts=%d max_buffered_values=%d publish_topic=%s publish_timeout=%s",
		PredictionsRawTopic, ConsumerGroup, strings.Join(c.KafkaBootstrapServers, ","),
		c.Postgres.describe(), c.Timescale.describe(), WindowLength, c.WindowGracePeriod,
		c.BridgePython, c.BridgeScript, c.BridgeRequestTimeout, c.BridgeMaxAttempts, c.MaxBufferedValues,
		DriftMetricsTopic, c.PublishTimeout,
	)
}
