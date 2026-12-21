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

// Fixed names (approved scope §4.2, OD-15).
const (
	// AlertsTopic is consumed (never created) by the router.
	AlertsTopic = "alerts.triggered"
	// DispatchTopic is produced by the relay and created only if missing.
	DispatchTopic = "notifications.dispatch"
	// RouterGroup is the router's consumer group.
	RouterGroup = "notification-router"
	// relayRole is the outbox relay's database role (migration 0020).
	relayRole = "fddp_notification_relay"
	// channelResource is the RBAC resource (policy.yaml, OD-4 = C).
	channelResource = "notification_channel"
	// quarantineSourceRouter labels router quarantine rows.
	quarantineSourceRouter = "router"
)

// Retry bounds of the router's database work and the relay's idle wait.
const (
	retryInitialBackoff = 200 * time.Millisecond
	retryMaxBackoff     = 30 * time.Second
)

// dbConfig holds one PostgreSQL connection's settings. The password is
// passed to pgx only; it is never logged or placed in an error.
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
	APIEnabled    bool
	RouterEnabled bool
	RelayEnabled  bool
	Port          string

	DB      dbConfig // fddp_notification (API, router)
	RelayDB dbConfig // fddp_notification_relay (relay)
	// RouterDB is the router's own login (Task 25, migration 0026:
	// fddp_notification_router), from NOTIFICATION_ROUTER_POSTGRES_USER and
	// _PASSWORD. Unset, the router uses DB (the pinned kits' fddp_app); a
	// login that is cut over to tenant assertions is refused at startup.
	RouterDB       dbConfig
	RouterOwnLogin bool

	KafkaBootstrapServers []string
	KafkaOperationTimeout time.Duration
	TopicPartitions       int32
	TopicReplication      int16
	MaxPollRecords        int
	RelayPollInterval     time.Duration
	RelayMaxIdle          time.Duration
	DBTimeout             time.Duration

	Keyring *delivery.Keyring
	SMTP    delivery.SMTPConfig
	Egress  delivery.EgressPolicy

	OIDCIssuerURL, OIDCClientID, OIDCTenantClaim, OIDCRoleClaim, OIDCScopeClaim string
}

func getEnvDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func boolEnv(key string, def bool) (bool, error) {
	switch v := os.Getenv(key); v {
	case "":
		return def, nil
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, fmt.Errorf("%s must be true or false", key)
	}
}

func intEnv(key string, def, lo, hi int) (int, error) {
	v := os.Getenv(key)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < lo || n > hi {
		return 0, fmt.Errorf("%s must be an integer in [%d, %d]", key, lo, hi)
	}
	return n, nil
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
// never values. Secrets are required only by the components that use
// them: the keyring, SMTP and egress settings by the API.
func loadConfig() (config, error) {
	var c config
	var errs []error
	var err error
	if c.APIEnabled, err = boolEnv("NOTIFICATION_API_ENABLED", true); err != nil {
		errs = append(errs, err)
	}
	if c.RouterEnabled, err = boolEnv("NOTIFICATION_ROUTER_ENABLED", true); err != nil {
		errs = append(errs, err)
	}
	if c.RelayEnabled, err = boolEnv("NOTIFICATION_RELAY_ENABLED", true); err != nil {
		errs = append(errs, err)
	}
	if !c.APIEnabled && !c.RouterEnabled && !c.RelayEnabled {
		errs = append(errs, errors.New("at least one of NOTIFICATION_API_ENABLED, NOTIFICATION_ROUTER_ENABLED, NOTIFICATION_RELAY_ENABLED must be true"))
	}
	c.Port = getEnvDefault("PORT", "8080")
	c.DB = dbConfig{Host: getEnvDefault("POSTGRES_HOST", "localhost"), Port: getEnvDefault("POSTGRES_PORT", "5432"),
		User: getEnvDefault("POSTGRES_USER", "fddp_notification"), Password: os.Getenv("POSTGRES_PASSWORD"), DBName: getEnvDefault("POSTGRES_DB", "fddp")}
	c.RelayDB = dbConfig{Host: c.DB.Host, Port: c.DB.Port, User: getEnvDefault("NOTIFICATION_RELAY_POSTGRES_USER", relayRole),
		Password: os.Getenv("NOTIFICATION_RELAY_POSTGRES_PASSWORD"), DBName: c.DB.DBName}
	if (c.APIEnabled || c.RouterEnabled) && c.DB.Password == "" {
		errs = append(errs, errors.New("POSTGRES_PASSWORD is required"))
	}
	c.RouterDB = c.DB
	if u := os.Getenv("NOTIFICATION_ROUTER_POSTGRES_USER"); u != "" {
		c.RouterOwnLogin = true
		c.RouterDB = dbConfig{Host: c.DB.Host, Port: c.DB.Port, User: u, Password: os.Getenv("NOTIFICATION_ROUTER_POSTGRES_PASSWORD"), DBName: c.DB.DBName}
		if c.RouterEnabled && c.RouterDB.Password == "" {
			errs = append(errs, errors.New("NOTIFICATION_ROUTER_POSTGRES_PASSWORD is required with NOTIFICATION_ROUTER_POSTGRES_USER"))
		}
	}
	if c.RelayEnabled && c.RelayDB.Password == "" {
		errs = append(errs, errors.New("NOTIFICATION_RELAY_POSTGRES_PASSWORD is required when the relay is enabled"))
	}
	for _, b := range strings.Split(getEnvDefault("KAFKA_BOOTSTRAP_SERVERS", "localhost:9092"), ",") {
		if b = strings.TrimSpace(b); b != "" {
			c.KafkaBootstrapServers = append(c.KafkaBootstrapServers, b)
		}
	}
	if (c.RouterEnabled || c.RelayEnabled) && len(c.KafkaBootstrapServers) == 0 {
		errs = append(errs, errors.New("KAFKA_BOOTSTRAP_SERVERS is required"))
	}
	if c.KafkaOperationTimeout, err = durationEnv("KAFKA_OPERATION_TIMEOUT", 10*time.Second); err != nil {
		errs = append(errs, err)
	}
	n, err := intEnv("NOTIFICATIONS_TOPIC_PARTITIONS", 6, 1, 1000)
	if err != nil {
		errs = append(errs, err)
	}
	c.TopicPartitions = int32(n)
	n, err = intEnv("NOTIFICATIONS_TOPIC_REPLICATION_FACTOR", 1, 1, 32)
	if err != nil {
		errs = append(errs, err)
	}
	c.TopicReplication = int16(n)
	if c.MaxPollRecords, err = intEnv("NOTIFICATION_MAX_POLL_RECORDS", 100, 1, 10000); err != nil {
		errs = append(errs, err)
	}
	if c.RelayPollInterval, err = durationEnv("NOTIFICATION_RELAY_POLL_INTERVAL", time.Second); err != nil {
		errs = append(errs, err)
	}
	if c.RelayMaxIdle, err = durationEnv("NOTIFICATION_RELAY_MAX_IDLE", 30*time.Second); err != nil {
		errs = append(errs, err)
	}
	if c.DBTimeout, err = durationEnv("NOTIFICATION_DB_TIMEOUT", 10*time.Second); err != nil {
		errs = append(errs, err)
	}
	if c.APIEnabled {
		if c.Keyring, err = delivery.ParseKeyring(os.Getenv("NOTIFICATION_SECRET_KEYS"), os.Getenv("NOTIFICATION_SECRET_ACTIVE_KEY_ID")); err != nil {
			errs = append(errs, errors.New("NOTIFICATION_SECRET_KEYS / NOTIFICATION_SECRET_ACTIVE_KEY_ID are missing or malformed"))
		}
		if c.SMTP, err = delivery.SMTPConfigFromEnv(); err != nil {
			errs = append(errs, err)
		}
		override, oerr := boolEnv("NOTIFICATION_EGRESS_TEST_OVERRIDE", false)
		if oerr != nil {
			errs = append(errs, oerr)
		}
		if c.Egress, err = delivery.NewEgressPolicy(os.Getenv("NOTIFICATION_WEBHOOK_ALLOWED_PORTS"), override); err != nil {
			errs = append(errs, err)
		}
		c.OIDCIssuerURL, c.OIDCClientID = os.Getenv("OIDC_ISSUER_URL"), os.Getenv("OIDC_CLIENT_ID")
		c.OIDCTenantClaim = getEnvDefault("OIDC_TENANT_CLAIM", "tenant_id")
		c.OIDCRoleClaim = getEnvDefault("OIDC_ROLE_CLAIM", "role")
		c.OIDCScopeClaim = getEnvDefault("OIDC_SCOPE_CLAIM", "scope")
		if c.OIDCIssuerURL == "" || c.OIDCClientID == "" {
			errs = append(errs, errors.New("OIDC_ISSUER_URL and OIDC_CLIENT_ID are required when the API is enabled"))
		}
	}
	return c, errors.Join(errs...)
}
