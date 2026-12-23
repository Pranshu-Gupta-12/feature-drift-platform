package main

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ConsumerGroup is fixed by the architecture (ADR-0006), not configuration.
const ConsumerGroup = "audit"

// Defaults. Every one is documented in README.md.
const (
	defaultKafkaBootstrap   = "localhost:9092"
	defaultTopic            = "audit.events"
	defaultPartitions       = 6
	defaultReplication      = 1
	defaultDeliveryTimeout  = 10 * time.Second
	defaultUploadTimeout    = 10 * time.Second
	defaultS3Region         = "us-east-1"
	defaultBucket           = "fddp-audit"
	defaultPostgresHost     = "localhost"
	defaultPostgresPort     = "5432"
	defaultPostgresDB       = "fddp"
	defaultPostgresSSLMode  = "disable"
	defaultRelayUser        = "fddp_audit_relay"
	defaultWriterUser       = "fddp_audit_writer"
	defaultReaderUser       = "fddp_audit_reader"   // Task 36: the API
	defaultExporterUser     = "fddp_audit_exporter" // Task 36: the export worker
	defaultAPIPort          = "8080"
	defaultExportPoll       = 2 * time.Second
	defaultRelayBatchSize   = 100
	defaultRelayPoll        = time.Second
	maxRelayBatchSize       = 1000
	minRelayPoll            = 50 * time.Millisecond
	maxRelayPoll            = time.Minute
	minOperationTimeout     = time.Second
	maxOperationTimeout     = 5 * time.Minute
	maxPartitions           = 1000
	maxReplicationFactor    = 32
	relayBackoffInitial     = time.Second
	relayBackoffMax         = 30 * time.Second
	sinkBackoffInitial      = time.Second
	sinkBackoffMax          = 30 * time.Second
	sanitisedErrorMaxLength = 256
)

// dbConfig is one PostgreSQL connection. Password is a credential: never
// log it (dsn() is passed straight to pgx and never printed).
type dbConfig struct {
	Host, Port, Database, SSLMode, User, Password string
}

func (d dbConfig) dsn() string {
	u := url.URL{Scheme: "postgres", User: url.UserPassword(d.User, d.Password), Host: d.Host + ":" + d.Port,
		Path: "/" + d.Database, RawQuery: "sslmode=" + url.QueryEscape(d.SSLMode)}
	return u.String()
}

// config is the validated configuration. AccessKeyID, SecretAccessKey and
// the database passwords are credentials: config must never be logged
// directly (use summary()).
type config struct {
	RelayEnabled bool
	SinkEnabled  bool
	// Task 36 (ADR-0026): the audit-log API and the export worker; both off
	// by default, so an existing deployment runs exactly as before.
	APIEnabled    bool
	ExportEnabled bool

	RelayDB    dbConfig
	SinkDB     dbConfig
	APIDB      dbConfig
	ExporterDB dbConfig

	APIPort            string
	OIDCIssuerURL      string
	OIDCClientID       string
	OIDCTenantClaim    string
	OIDCRoleClaim      string
	ExportPollInterval time.Duration

	KafkaBootstrapServers []string
	Topic                 string
	Partitions            int32
	ReplicationFactor     int16
	DeliveryTimeout       time.Duration

	S3Endpoint      string // empty → AWS default endpoint resolution
	S3Region        string
	Bucket          string
	AccessKeyID     string
	SecretAccessKey string
	ForcePathStyle  bool
	UploadTimeout   time.Duration

	RelayBatchSize    int
	RelayPollInterval time.Duration
}

var (
	bucketPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	ipLikePattern = regexp.MustCompile(`^\d+\.\d+\.\d+\.\d+$`)
	topicPattern  = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,249}$`)
	rolePattern   = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)
	sslModes      = map[string]bool{"disable": true, "allow": true, "prefer": true, "require": true, "verify-ca": true, "verify-full": true}
)

// loadConfig reads and validates configuration. getenv is os.Getenv in
// production and a map lookup in tests. All problems are reported
// together; messages never contain credential values.
func loadConfig(getenv func(string) string) (config, error) {
	var errs []error
	get := func(k, def string) string {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			return v
		}
		return def
	}
	boolean := func(k string, def bool) bool {
		raw := get(k, "")
		if raw == "" {
			return def
		}
		v, err := strconv.ParseBool(raw)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %q is not a boolean", k, raw))
			return def
		}
		return v
	}
	integer := func(k string, def, lo, hi int) int {
		raw := get(k, "")
		if raw == "" {
			return def
		}
		n, err := strconv.Atoi(raw)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %q is not an integer", k, raw))
			return def
		}
		if n < lo || n > hi {
			errs = append(errs, fmt.Errorf("%s: %d is out of range [%d, %d]", k, n, lo, hi))
		}
		return n
	}
	dur := func(k string, def, lo, hi time.Duration) time.Duration {
		raw := get(k, "")
		if raw == "" {
			return def
		}
		d, err := time.ParseDuration(raw)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %q is not a duration (e.g. 10s)", k, raw))
			return def
		}
		if d < lo || d > hi {
			errs = append(errs, fmt.Errorf("%s: %s is out of range [%s, %s]", k, d, lo, hi))
		}
		return d
	}

	c := config{
		RelayEnabled:      boolean("AUDIT_RELAY_ENABLED", true),
		SinkEnabled:       boolean("AUDIT_SINK_ENABLED", true),
		Topic:             get("AUDIT_TOPIC", defaultTopic),
		Partitions:        int32(integer("AUDIT_TOPIC_PARTITIONS", defaultPartitions, 1, maxPartitions)),
		ReplicationFactor: int16(integer("AUDIT_TOPIC_REPLICATION_FACTOR", defaultReplication, 1, maxReplicationFactor)),
		DeliveryTimeout:   dur("KAFKA_DELIVERY_TIMEOUT", defaultDeliveryTimeout, minOperationTimeout, maxOperationTimeout),
		S3Region:          get("S3_REGION", defaultS3Region),
		Bucket:            get("AUDIT_BUCKET", defaultBucket),
		AccessKeyID:       get("S3_ACCESS_KEY_ID", ""),
		SecretAccessKey:   get("S3_SECRET_ACCESS_KEY", ""),
		ForcePathStyle:    boolean("S3_FORCE_PATH_STYLE", true),
		UploadTimeout:     dur("S3_UPLOAD_TIMEOUT", defaultUploadTimeout, minOperationTimeout, maxOperationTimeout),
		RelayBatchSize:    integer("AUDIT_RELAY_BATCH_SIZE", defaultRelayBatchSize, 1, maxRelayBatchSize),
		RelayPollInterval: dur("AUDIT_RELAY_POLL_INTERVAL", defaultRelayPoll, minRelayPoll, maxRelayPoll),
	}
	c.APIEnabled = boolean("AUDIT_API_ENABLED", false)
	c.ExportEnabled = boolean("AUDIT_EXPORT_ENABLED", false)
	c.APIPort = get("PORT", defaultAPIPort)
	c.ExportPollInterval = dur("AUDIT_EXPORT_POLL_INTERVAL", defaultExportPoll, minRelayPoll, maxRelayPoll)
	if !c.RelayEnabled && !c.SinkEnabled && !c.APIEnabled && !c.ExportEnabled {
		errs = append(errs, errors.New("AUDIT_RELAY_ENABLED, AUDIT_SINK_ENABLED, AUDIT_API_ENABLED and AUDIT_EXPORT_ENABLED are all false: nothing to run"))
	}
	if c.APIEnabled {
		if p, err := strconv.Atoi(c.APIPort); err != nil || p < 1 || p > 65535 {
			errs = append(errs, fmt.Errorf("PORT: %q is not a valid port", c.APIPort))
		}
		c.OIDCIssuerURL, c.OIDCClientID = get("OIDC_ISSUER_URL", ""), get("OIDC_CLIENT_ID", "")
		c.OIDCTenantClaim, c.OIDCRoleClaim = get("OIDC_TENANT_CLAIM", "tenant_id"), get("OIDC_ROLE_CLAIM", "role")
		if c.OIDCIssuerURL == "" || c.OIDCClientID == "" {
			errs = append(errs, errors.New("AUDIT_API_ENABLED: OIDC_ISSUER_URL and OIDC_CLIENT_ID are required"))
		}
	}

	base := dbConfig{
		Host:     get("POSTGRES_HOST", defaultPostgresHost),
		Port:     get("POSTGRES_PORT", defaultPostgresPort),
		Database: get("POSTGRES_DB", defaultPostgresDB),
		SSLMode:  get("POSTGRES_SSLMODE", defaultPostgresSSLMode),
	}
	if p, err := strconv.Atoi(base.Port); err != nil || p < 1 || p > 65535 {
		errs = append(errs, fmt.Errorf("POSTGRES_PORT: %q is not a valid port", base.Port))
	}
	if !sslModes[base.SSLMode] {
		errs = append(errs, fmt.Errorf("POSTGRES_SSLMODE: %q is not a libpq sslmode", base.SSLMode))
	}
	if base.Database == "" || strings.ContainsAny(base.Database, "/?#") {
		errs = append(errs, fmt.Errorf("POSTGRES_DB: %q is not a valid database name", base.Database))
	}
	db := func(enabled bool, userKey, defUser, passKey string) dbConfig {
		d := base
		d.User, d.Password = get(userKey, defUser), getenv(passKey)
		if enabled {
			if !rolePattern.MatchString(d.User) {
				errs = append(errs, fmt.Errorf("%s: %q is not a valid role name", userKey, d.User))
			}
			if d.Password == "" {
				errs = append(errs, fmt.Errorf("%s: required", passKey))
			}
		}
		return d
	}
	c.RelayDB = db(c.RelayEnabled, "AUDIT_RELAY_POSTGRES_USER", defaultRelayUser, "AUDIT_RELAY_POSTGRES_PASSWORD")
	c.SinkDB = db(c.SinkEnabled, "AUDIT_SINK_POSTGRES_USER", defaultWriterUser, "AUDIT_SINK_POSTGRES_PASSWORD")
	c.APIDB = db(c.APIEnabled, "AUDIT_API_POSTGRES_USER", defaultReaderUser, "AUDIT_API_POSTGRES_PASSWORD")
	c.ExporterDB = db(c.ExportEnabled, "AUDIT_EXPORT_POSTGRES_USER", defaultExporterUser, "AUDIT_EXPORT_POSTGRES_PASSWORD")

	for _, b := range strings.Split(get("KAFKA_BOOTSTRAP_SERVERS", defaultKafkaBootstrap), ",") {
		if b = strings.TrimSpace(b); b != "" {
			c.KafkaBootstrapServers = append(c.KafkaBootstrapServers, b)
		}
	}
	if len(c.KafkaBootstrapServers) == 0 {
		errs = append(errs, errors.New("KAFKA_BOOTSTRAP_SERVERS: no brokers given"))
	}
	if !topicPattern.MatchString(c.Topic) || c.Topic == "." || c.Topic == ".." {
		errs = append(errs, fmt.Errorf("AUDIT_TOPIC: %q is not a valid Kafka topic name", c.Topic))
	}

	// Object storage: the relay writes events; the export worker writes
	// export files and the API reads them back (download).
	if c.RelayEnabled || c.APIEnabled || c.ExportEnabled {
		if raw := get("S3_ENDPOINT", ""); raw != "" {
			ep, err := validateEndpoint(raw)
			if err != nil {
				errs = append(errs, fmt.Errorf("S3_ENDPOINT: %w", err))
			}
			c.S3Endpoint = ep
		}
		if !bucketPattern.MatchString(c.Bucket) || strings.Contains(c.Bucket, "..") || ipLikePattern.MatchString(c.Bucket) {
			errs = append(errs, fmt.Errorf("AUDIT_BUCKET: %q is not a valid S3 bucket name", c.Bucket))
		}
		if c.S3Region == "" {
			errs = append(errs, errors.New("S3_REGION: must not be empty"))
		}
		if c.AccessKeyID == "" {
			errs = append(errs, errors.New("S3_ACCESS_KEY_ID: required"))
		}
		if c.SecretAccessKey == "" {
			errs = append(errs, errors.New("S3_SECRET_ACCESS_KEY: required"))
		}
	}

	if len(errs) > 0 {
		return config{}, fmt.Errorf("audit-service: invalid configuration: %w", errors.Join(errs...))
	}
	return c, nil
}

// validateEndpoint accepts only http(s)://host[:port] with no user info
// (credentials in a URL would end up in logs), path, query or fragment.
func validateEndpoint(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("not a valid URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", errors.New("scheme must be http or https")
	}
	if u.User != nil {
		return "", errors.New("must not contain user info; set credentials via S3_ACCESS_KEY_ID / S3_SECRET_ACCESS_KEY")
	}
	if u.Host == "" || u.Hostname() == "" {
		return "", errors.New("missing host")
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("must not contain a path, query or fragment")
	}
	return u.Scheme + "://" + u.Host, nil
}

// summary is the only form of the configuration that may be logged. It
// omits every credential.
func (c config) summary() string {
	ep := c.S3Endpoint
	if ep == "" {
		ep = "(aws default)"
	}
	return fmt.Sprintf("relay=%t sink=%t api=%t export=%t topic=%s group=%s brokers=%s db=%s:%s/%s relay_user=%s sink_user=%s api_user=%s export_user=%s bucket=%s region=%s endpoint=%s path_style=%t batch=%d poll=%s",
		c.RelayEnabled, c.SinkEnabled, c.APIEnabled, c.ExportEnabled, c.Topic, ConsumerGroup, strings.Join(c.KafkaBootstrapServers, ","),
		c.RelayDB.Host, c.RelayDB.Port, c.RelayDB.Database, c.RelayDB.User, c.SinkDB.User, c.APIDB.User, c.ExporterDB.User,
		c.Bucket, c.S3Region, ep, c.ForcePathStyle, c.RelayBatchSize, c.RelayPollInterval)
}
