package main

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	delivery "github.com/feature-drift-platform/packages/notification-delivery"
)

// Fixed names (approved scope §4.3).
const (
	// DispatchTopic is consumed (never created) by the worker; the
	// notification-service relay creates it.
	DispatchTopic = "notifications.dispatch"
	// ConsumerGroup is the worker's consumer group.
	ConsumerGroup = "notification-dispatch"
	// quarantineSource labels worker quarantine rows.
	quarantineSource = "worker"
)

const (
	retryInitialBackoff = 200 * time.Millisecond
	retryMaxBackoff     = 30 * time.Second
	shutdownTimeout     = 45 * time.Second
	// sendTimeout bounds one adapter call (the SMTP client's own total
	// timeout; the webhook client's is 10 s).
	sendTimeout = delivery.SMTPTimeout
	// defaultClaimTTL = send timeout + margin (§7.4).
	defaultClaimTTL = sendTimeout + 30*time.Second
)

type dbConfig struct {
	Host, Port, User, Password, DBName string
}

func (c dbConfig) dsn() string {
	u := url.URL{Scheme: "postgres", User: url.UserPassword(c.User, c.Password), Host: c.Host + ":" + c.Port, Path: "/" + c.DBName}
	return u.String()
}

// String never includes the password.
func (c dbConfig) String() string {
	return fmt.Sprintf("host=%s port=%s db=%s user=%s", c.Host, c.Port, c.DBName, c.User)
}

type config struct {
	DB                    dbConfig
	KafkaBootstrapServers []string
	KafkaOperationTimeout time.Duration
	MaxPollRecords        int
	DBTimeout             time.Duration
	ClaimTTL              time.Duration

	Keyring *delivery.Keyring
	SMTP    delivery.SMTPConfig
	Egress  delivery.EgressPolicy

	// PagerDutyEventsURL (Task 21, OD-7 A): platform-level only, never
	// tenant-settable. Default: the documented US endpoint. Its host must be
	// in delivery.PagerDutyEventsHosts; with FDDP_ENVIRONMENT=test it must be
	// a loopback address instead, and when it is unset in the test
	// environment PagerDuty delivery is disabled (fail closed, no default).
	PagerDutyEventsURL string
}

func getEnvDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func durationEnv(key string, def time.Duration) (time.Duration, error) {
	v := os.Getenv(key)
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration", key)
	}
	return d, nil
}

// loadConfig reads and validates the environment. Errors name variables,
// never values; every error is fatal at startup.
func loadConfig() (config, error) {
	var c config
	var errs []error
	c.DB = dbConfig{Host: getEnvDefault("POSTGRES_HOST", "localhost"), Port: getEnvDefault("POSTGRES_PORT", "5432"),
		User: getEnvDefault("POSTGRES_USER", "fddp_dispatch"), Password: os.Getenv("POSTGRES_PASSWORD"), DBName: getEnvDefault("POSTGRES_DB", "fddp")}
	if c.DB.Password == "" {
		errs = append(errs, errors.New("POSTGRES_PASSWORD is required"))
	}
	for _, b := range strings.Split(getEnvDefault("KAFKA_BOOTSTRAP_SERVERS", "localhost:9092"), ",") {
		if b = strings.TrimSpace(b); b != "" {
			c.KafkaBootstrapServers = append(c.KafkaBootstrapServers, b)
		}
	}
	if len(c.KafkaBootstrapServers) == 0 {
		errs = append(errs, errors.New("KAFKA_BOOTSTRAP_SERVERS is required"))
	}
	var err error
	if c.KafkaOperationTimeout, err = durationEnv("KAFKA_OPERATION_TIMEOUT", 10*time.Second); err != nil {
		errs = append(errs, err)
	}
	if c.DBTimeout, err = durationEnv("NOTIFICATION_DB_TIMEOUT", 10*time.Second); err != nil {
		errs = append(errs, err)
	}
	if c.ClaimTTL, err = durationEnv("NOTIFICATION_CLAIM_TTL", defaultClaimTTL); err != nil {
		errs = append(errs, err)
	} else if c.ClaimTTL < sendTimeout+5*time.Second || c.ClaimTTL > maxClaimTTL {
		errs = append(errs, fmt.Errorf("NOTIFICATION_CLAIM_TTL must be between %s (send timeout + margin) and %s", sendTimeout+5*time.Second, maxClaimTTL))
	}
	c.MaxPollRecords = 50
	if v := os.Getenv("NOTIFICATION_MAX_POLL_RECORDS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 10000 {
			errs = append(errs, errors.New("NOTIFICATION_MAX_POLL_RECORDS must be an integer in [1, 10000]"))
		}
		c.MaxPollRecords = n
	}
	if c.Keyring, err = delivery.ParseKeyring(os.Getenv("NOTIFICATION_SECRET_KEYS"), os.Getenv("NOTIFICATION_SECRET_ACTIVE_KEY_ID")); err != nil {
		errs = append(errs, errors.New("NOTIFICATION_SECRET_KEYS / NOTIFICATION_SECRET_ACTIVE_KEY_ID are missing or malformed"))
	}
	if c.SMTP, err = delivery.SMTPConfigFromEnv(); err != nil {
		errs = append(errs, err)
	}
	override := false
	switch v := os.Getenv("NOTIFICATION_EGRESS_TEST_OVERRIDE"); v {
	case "", "false":
	case "true":
		override = true
	default:
		errs = append(errs, errors.New("NOTIFICATION_EGRESS_TEST_OVERRIDE must be true or false"))
	}
	if c.Egress, err = delivery.NewEgressPolicy(os.Getenv("NOTIFICATION_WEBHOOK_ALLOWED_PORTS"), override); err != nil {
		errs = append(errs, err)
	}
	c.PagerDutyEventsURL = os.Getenv("PAGERDUTY_EVENTS_URL")
	if c.PagerDutyEventsURL == "" && !delivery.IsTestEnvironment() {
		c.PagerDutyEventsURL = delivery.DefaultPagerDutyEventsURL
	}
	if c.PagerDutyEventsURL != "" {
		if err := delivery.ValidatePagerDutyEventsURL(c.PagerDutyEventsURL, delivery.IsTestEnvironment()); err != nil {
			errs = append(errs, errors.New("PAGERDUTY_EVENTS_URL must be https://<an allowed PagerDuty Events API host>/v2/enqueue (a loopback address when FDDP_ENVIRONMENT=test)"))
		}
	}
	return c, errors.Join(errs...)
}
