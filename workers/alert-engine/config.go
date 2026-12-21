package main

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Fixed by the architecture (ADR-0008) — not configurable.
const (
	// MeasurementsTopic carries DriftMetricsComputedEvent records published
	// by the stream worker after each window's metrics transaction commits.
	MeasurementsTopic = "drift.metrics.computed"
	// AlertsTopic is EDD §17.2's alerts.triggered (AlertTriggeredEvent).
	AlertsTopic = "alerts.triggered"
	// ConsumerGroup is the engine's Kafka consumer group.
	ConsumerGroup = "alert-engine"
	// relayRole is the database role the outbox relay connects as (0019).
	relayRole = "fddp_alert_relay"
	// auditSubject names the engine in compliance audit records.
	auditSubject = "alert-engine"

	// MaxRecordBytes bounds one measurement record (Kafka's default
	// message.max.bytes); larger records are quarantined.
	MaxRecordBytes = 1 << 20
	// MaxMeasurementsPerEvent is the stream worker's chunk size.
	MaxMeasurementsPerEvent = 1000
	// maxFeatureNameBytes mirrors the Alert Rule Service limit: a longer
	// feature name can never match a rule.
	maxFeatureNameBytes = 256

	// Retry backoff for retryable failures: 1s doubling to 30s.
	retryInitialBackoff = time.Second
	retryMaxBackoff     = 30 * time.Second
	// ShutdownTimeout bounds graceful shutdown.
	ShutdownTimeout = 30 * time.Second
)

// dbConfig describes one PostgreSQL connection. Password is a credential:
// it is never logged and never included in errors.
type dbConfig struct {
	Host     string
	Port     int
	User     string
	Password string
	DB       string
}

func (d dbConfig) connString() string {
	u := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(d.User, d.Password),
		Host:   net.JoinHostPort(d.Host, strconv.Itoa(d.Port)),
		Path:   "/" + d.DB,
	}
	return u.String()
}

// describe is the loggable form: no password.
func (d dbConfig) describe() string {
	return fmt.Sprintf("host=%s port=%d user=%s db=%s", d.Host, d.Port, d.User, d.DB)
}

type config struct {
	KafkaBootstrapServers []string
	KafkaOperationTimeout time.Duration

	// Postgres is the evaluator's connection (fddp_alert_engine); Relay is the outbox
	// relay's (fddp_alert_relay) on the same database.
	Postgres dbConfig
	Relay    dbConfig

	EvaluatorEnabled bool
	RelayEnabled     bool

	// DefaultSuppressionWindow applies to rules whose suppression_window is
	// NULL (EDD §21 "default e.g. 1 hour").
	DefaultSuppressionWindow time.Duration
	DBOperationTimeout       time.Duration
	MaxPollRecords           int
	RelayPollInterval        time.Duration

	AlertsTopicPartitions        int32
	AlertsTopicReplicationFactor int16

	// Task 29 (ADR-0019): the concept-evaluation queue loop (runs with the
	// evaluator, on its connection).
	ConceptEnabled                  bool
	ConceptPollInterval             time.Duration
	ConceptLookbackDays             int
	DefaultConceptSuppressionWindow time.Duration
}

type envSource func(string) string

// loadConfig reads and validates the configuration, reporting every problem
// at once. Messages name variables and ranges, never credential values.
func loadConfig(getenv envSource) (config, error) {
	var errs []error
	get := func(k, def string) string {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			return v
		}
		return def
	}
	dur := func(k string, def, lo, hi time.Duration) time.Duration {
		raw := get(k, "")
		if raw == "" {
			return def
		}
		d, err := time.ParseDuration(raw)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %q is not a duration (e.g. 30s, 5m)", k, raw))
			return def
		}
		if d < lo || d > hi {
			errs = append(errs, fmt.Errorf("%s: %s is out of range [%s, %s]", k, d, lo, hi))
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
	boolean := func(k string, def bool) bool {
		raw := get(k, "")
		if raw == "" {
			return def
		}
		b, err := strconv.ParseBool(raw)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %q is not a boolean", k, raw))
			return def
		}
		return b
	}
	nonEmpty := func(k, def string) string {
		v := get(k, def)
		if v == "" {
			errs = append(errs, fmt.Errorf("%s: must not be empty", k))
		}
		return v
	}

	host := nonEmpty("POSTGRES_HOST", "localhost")
	port := int(integer("POSTGRES_PORT", 5432, 1, 65535))
	db := nonEmpty("POSTGRES_DB", "fddp")
	c := config{
		KafkaOperationTimeout: dur("KAFKA_OPERATION_TIMEOUT", 10*time.Second, time.Second, 10*time.Minute),
		Postgres: dbConfig{Host: host, Port: port, DB: db,
			User: nonEmpty("POSTGRES_USER", "fddp_alert_engine"), Password: getenv("POSTGRES_PASSWORD")},
		Relay: dbConfig{Host: host, Port: port, DB: db,
			User: nonEmpty("ALERT_RELAY_POSTGRES_USER", relayRole), Password: getenv("ALERT_RELAY_POSTGRES_PASSWORD")},
		EvaluatorEnabled:             boolean("ALERT_ENGINE_EVALUATOR_ENABLED", true),
		RelayEnabled:                 boolean("ALERT_ENGINE_RELAY_ENABLED", true),
		DBOperationTimeout:           dur("DB_OPERATION_TIMEOUT", 10*time.Second, time.Second, 10*time.Minute),
		MaxPollRecords:               int(integer("ALERT_ENGINE_MAX_POLL_RECORDS", 100, 1, 10_000)),
		RelayPollInterval:            dur("ALERT_RELAY_POLL_INTERVAL", time.Second, 10*time.Millisecond, time.Minute),
		AlertsTopicPartitions:        int32(integer("ALERTS_TOPIC_PARTITIONS", 6, 1, 1000)),
		AlertsTopicReplicationFactor: int16(integer("ALERTS_TOPIC_REPLICATION_FACTOR", 1, 1, 32)),
		ConceptEnabled:               boolean("ALERT_ENGINE_CONCEPT_ENABLED", true),
		ConceptPollInterval:          dur("ALERT_ENGINE_CONCEPT_POLL_INTERVAL", 30*time.Second, time.Second, time.Hour),
		ConceptLookbackDays:          int(integer("ALERT_ENGINE_CONCEPT_LOOKBACK_DAYS", 30, 7, 90)),
	}
	craw := get("ALERT_ENGINE_DEFAULT_CONCEPT_SUPPRESSION", "7d")
	if w, err := parseConceptSuppressionWindow(craw); err != nil {
		errs = append(errs, fmt.Errorf("ALERT_ENGINE_DEFAULT_CONCEPT_SUPPRESSION: %q must be <n>d (1-30)", craw))
	} else {
		c.DefaultConceptSuppressionWindow = w
	}
	raw := get("ALERT_ENGINE_DEFAULT_SUPPRESSION_WINDOW", "1h")
	if w, err := parseSuppressionWindow(raw); err != nil {
		errs = append(errs, fmt.Errorf("ALERT_ENGINE_DEFAULT_SUPPRESSION_WINDOW: %q must be <n>m (5-10080, multiple of 5) or <n>h (1-168)", raw))
	} else {
		c.DefaultSuppressionWindow = w
	}
	for _, b := range strings.Split(get("KAFKA_BOOTSTRAP_SERVERS", "localhost:9092"), ",") {
		if b = strings.TrimSpace(b); b != "" {
			c.KafkaBootstrapServers = append(c.KafkaBootstrapServers, b)
		}
	}
	if len(c.KafkaBootstrapServers) == 0 {
		errs = append(errs, errors.New("KAFKA_BOOTSTRAP_SERVERS: no brokers given"))
	}
	if !c.EvaluatorEnabled && !c.RelayEnabled {
		errs = append(errs, errors.New("ALERT_ENGINE_EVALUATOR_ENABLED, ALERT_ENGINE_RELAY_ENABLED: at least one must be true"))
	}
	if len(errs) > 0 {
		return config{}, fmt.Errorf("alert-engine: invalid configuration: %w", errors.Join(errs...))
	}
	return c, nil
}

// summary is the only form of the configuration that may be logged.
func (c config) summary() string {
	return fmt.Sprintf(
		"measurements_topic=%s alerts_topic=%s group=%s brokers=%s postgres=[%s] relay=[%s] evaluator=%t relay_enabled=%t default_suppression=%s max_poll_records=%d concept=%t concept_poll=%s concept_lookback_days=%d concept_default_suppression=%s",
		MeasurementsTopic, AlertsTopic, ConsumerGroup, strings.Join(c.KafkaBootstrapServers, ","),
		c.Postgres.describe(), c.Relay.describe(), c.EvaluatorEnabled, c.RelayEnabled,
		c.DefaultSuppressionWindow, c.MaxPollRecords, c.ConceptEnabled, c.ConceptPollInterval, c.ConceptLookbackDays,
		c.DefaultConceptSuppressionWindow)
}
