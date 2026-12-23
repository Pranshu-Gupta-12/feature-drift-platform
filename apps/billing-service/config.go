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

// Fixed by the architecture (EDD §12, §17.2; ADR-0027), not configuration.
const (
	ConsumerGroup       = "billing-usage"
	PredictionsRawTopic = "predictions.raw"
)

const (
	defaultMeterUser   = "fddp_usage_meter"
	defaultAPIUser     = "fddp_usage"
	defaultBucket      = "fddp-raw-predictions" // the archival worker's bucket
	defaultStorageHour = 2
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

// config is the validated configuration. The S3 keys and the database
// passwords are credentials: never log config directly (use summary()).
type config struct {
	MeterEnabled, StorageEnabled, APIEnabled bool

	MeterDB, APIDB dbConfig

	KafkaBootstrapServers []string

	APIPort         string
	OIDCIssuerURL   string
	OIDCClientID    string
	OIDCTenantClaim string
	OIDCRoleClaim   string

	S3Endpoint      string // empty → AWS default endpoint resolution
	S3Region        string
	Bucket          string
	AccessKeyID     string
	SecretAccessKey string
	ForcePathStyle  bool
	S3Timeout       time.Duration

	StorageHour     int           // UTC hour of the daily measurement
	StorageInterval time.Duration // > 0 replaces the daily schedule
}

var (
	bucketPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	ipLikePattern = regexp.MustCompile(`^\d+\.\d+\.\d+\.\d+$`)
	rolePattern   = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)
	sslModes      = map[string]bool{"disable": true, "allow": true, "prefer": true, "require": true, "verify-ca": true, "verify-full": true}
)

// envReader reads settings and collects every problem, so that they are
// reported together. Messages never contain credential values.
type envReader struct {
	getenv func(string) string
	errs   []error
}

func (e *envReader) failf(format string, args ...any) {
	e.errs = append(e.errs, fmt.Errorf(format, args...))
}

func (e *envReader) get(k, def string) string {
	if v := strings.TrimSpace(e.getenv(k)); v != "" {
		return v
	}
	return def
}

func (e *envReader) required(k string) string {
	v := e.get(k, "")
	if v == "" {
		e.failf("%s: required", k)
	}
	return v
}

func (e *envReader) boolean(k string, def bool) bool {
	raw := e.get(k, "")
	if raw == "" {
		return def
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		e.failf("%s: %q is not a boolean", k, raw)
	}
	return v
}

func (e *envReader) integer(k string, def, lo, hi int) int {
	raw := e.get(k, "")
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < lo || n > hi {
		e.failf("%s: %q is not an integer from %d to %d", k, raw, lo, hi)
	}
	return n
}

func (e *envReader) duration(k string, def, lo, hi time.Duration) time.Duration {
	raw := e.get(k, "")
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < lo || d > hi {
		e.failf("%s: %q is not a duration from %s to %s", k, raw, lo, hi)
	}
	return d
}

// loadConfig reads and validates the configuration. getenv is os.Getenv in
// production and a map lookup in tests.
func loadConfig(getenv func(string) string) (config, error) {
	e := &envReader{getenv: getenv}
	c := config{
		MeterEnabled:   e.boolean("USAGE_METER_ENABLED", true),
		StorageEnabled: e.boolean("USAGE_STORAGE_ENABLED", true),
		APIEnabled:     e.boolean("USAGE_API_ENABLED", true),
	}
	if !c.MeterEnabled && !c.StorageEnabled && !c.APIEnabled {
		e.failf("USAGE_METER_ENABLED, USAGE_STORAGE_ENABLED and USAGE_API_ENABLED are all false: nothing to run")
	}
	base := e.database()
	if c.MeterEnabled || c.StorageEnabled {
		c.MeterDB = e.login(base, "USAGE_METER_POSTGRES_USER", defaultMeterUser, "USAGE_METER_POSTGRES_PASSWORD")
	}
	if c.MeterEnabled {
		c.KafkaBootstrapServers = e.brokers()
	}
	if c.StorageEnabled {
		e.storage(&c)
	}
	if c.APIEnabled {
		c.APIDB = e.login(base, "USAGE_API_POSTGRES_USER", defaultAPIUser, "USAGE_API_POSTGRES_PASSWORD")
		c.APIPort = strconv.Itoa(e.integer("PORT", 8080, 1, 65535))
		c.OIDCIssuerURL, c.OIDCClientID = e.required("OIDC_ISSUER_URL"), e.required("OIDC_CLIENT_ID")
		c.OIDCTenantClaim, c.OIDCRoleClaim = e.get("OIDC_TENANT_CLAIM", "tenant_id"), e.get("OIDC_ROLE_CLAIM", "role")
	}
	if len(e.errs) > 0 {
		return config{}, fmt.Errorf("invalid configuration: %w", errors.Join(e.errs...))
	}
	return c, nil
}

func (e *envReader) database() dbConfig {
	d := dbConfig{
		Host:     e.get("POSTGRES_HOST", "localhost"),
		Port:     strconv.Itoa(e.integer("POSTGRES_PORT", 5432, 1, 65535)),
		Database: e.get("POSTGRES_DB", "fddp"),
		SSLMode:  e.get("POSTGRES_SSLMODE", "disable"),
	}
	if !sslModes[d.SSLMode] {
		e.failf("POSTGRES_SSLMODE: %q is not a libpq sslmode", d.SSLMode)
	}
	if strings.ContainsAny(d.Database, "/?#") {
		e.failf("POSTGRES_DB: %q is not a valid database name", d.Database)
	}
	return d
}

func (e *envReader) login(base dbConfig, userKey, defUser, passwordKey string) dbConfig {
	base.User, base.Password = e.get(userKey, defUser), e.required(passwordKey)
	if !rolePattern.MatchString(base.User) {
		e.failf("%s: %q is not a valid role name", userKey, base.User)
	}
	return base
}

func (e *envReader) brokers() []string {
	var out []string
	for _, b := range strings.Split(e.get("KAFKA_BOOTSTRAP_SERVERS", "localhost:9092"), ",") {
		if b = strings.TrimSpace(b); b != "" {
			out = append(out, b)
		}
	}
	if len(out) == 0 {
		e.failf("KAFKA_BOOTSTRAP_SERVERS: no brokers given")
	}
	return out
}

func (e *envReader) storage(c *config) {
	if raw := e.get("S3_ENDPOINT", ""); raw != "" {
		ep, err := validateEndpoint(raw)
		if err != nil {
			e.failf("S3_ENDPOINT: %w", err)
		}
		c.S3Endpoint = ep
	}
	c.S3Region = e.get("S3_REGION", "us-east-1")
	c.Bucket = e.get("ARCHIVE_BUCKET", defaultBucket)
	if !bucketPattern.MatchString(c.Bucket) || strings.Contains(c.Bucket, "..") || ipLikePattern.MatchString(c.Bucket) {
		e.failf("ARCHIVE_BUCKET: %q is not a valid S3 bucket name", c.Bucket)
	}
	c.AccessKeyID, c.SecretAccessKey = e.required("S3_ACCESS_KEY_ID"), e.required("S3_SECRET_ACCESS_KEY")
	c.ForcePathStyle = e.boolean("S3_FORCE_PATH_STYLE", true)
	c.S3Timeout = e.duration("S3_TIMEOUT", 30*time.Second, time.Second, 5*time.Minute)
	c.StorageHour = e.integer("USAGE_STORAGE_HOUR", defaultStorageHour, 0, 23)
	c.StorageInterval = e.duration("USAGE_STORAGE_INTERVAL", 0, time.Second, 24*time.Hour)
}

// validateEndpoint accepts only http(s)://host[:port] with no user info
// (credentials in a URL would end up in logs), path, query or fragment.
func validateEndpoint(raw string) (string, error) {
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return "", errors.New("not a valid URL")
	case u.Scheme != "http" && u.Scheme != "https":
		return "", errors.New("scheme must be http or https")
	case u.User != nil:
		return "", errors.New("must not contain user info; use S3_ACCESS_KEY_ID / S3_SECRET_ACCESS_KEY")
	case u.Hostname() == "":
		return "", errors.New("missing host")
	case (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "":
		return "", errors.New("must not contain a path, query or fragment")
	}
	return u.Scheme + "://" + u.Host, nil
}

// summary is the only form of the configuration that may be logged. It
// omits every credential.
func (c config) summary() string {
	schedule := fmt.Sprintf("daily at %02d:00 UTC", c.StorageHour)
	if c.StorageInterval > 0 {
		schedule = "every " + c.StorageInterval.String()
	}
	return fmt.Sprintf("meter=%t storage=%t api=%t topic=%s group=%s brokers=%s meter_user=%s api_user=%s bucket=%s storage_schedule=%q",
		c.MeterEnabled, c.StorageEnabled, c.APIEnabled, PredictionsRawTopic, ConsumerGroup, strings.Join(c.KafkaBootstrapServers, ","),
		c.MeterDB.User, c.APIDB.User, c.Bucket, schedule)
}
