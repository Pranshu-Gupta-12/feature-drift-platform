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

// The topic and consumer group are fixed by the architecture, not
// configuration: EDD §17.2 "Archival Workers (consumer group: archive)"
// reading predictions.raw, which apps/ingestion-service (Task 12) owns.
const (
	PredictionsRawTopic = "predictions.raw"
	ConsumerGroup       = "archive"

	// Task 27 (ADR-0017): ARCHIVE_SOURCE=ground_truth archives delayed
	// labels instead, under the key root "ground_truth/".
	SourcePredictions        = "predictions"
	SourceGroundTruth        = "ground_truth"
	GroundTruthRawTopic      = "ground_truth.raw"
	GroundTruthConsumerGroup = "archive-ground-truth"
	GroundTruthRoot          = "ground_truth/"
)

// Defaults. Every one is documented in README.md.
const (
	defaultKafkaBootstrap = "localhost:9092"
	defaultKafkaOpTimeout = 10 * time.Second
	defaultUploadTimeout  = 30 * time.Second
	defaultFlushMaxEvents = 10000
	defaultFlushInterval  = 60 * time.Second
	defaultS3Region       = "us-east-1"
	defaultBucket         = "fddp-raw-predictions"
	defaultForcePathStyle = true
	maxFlushMaxEvents     = 1_000_000
	// r7: cap on rows buffered across ALL (tenant, date, partition)
	// buffers. Each buffer is bounded by FlushMaxEvents, but the number of
	// buffers grows with tenants and dates; reaching this cap flushes
	// every buffer.
	defaultMaxBufferedEvents = 100_000
	maxMaxBufferedEvents     = 10_000_000
	minFlushInterval         = time.Second
	maxFlushInterval         = 24 * time.Hour
	minOperationTimeout      = time.Second
	maxOperationTimeout      = 10 * time.Minute
)

// config is the worker's validated configuration. SecretAccessKey and
// AccessKeyID are credentials: config must never be logged directly
// (use summary(), which omits them).
type config struct {
	// Source is SourcePredictions (default) or SourceGroundTruth.
	Source                string
	KafkaBootstrapServers []string
	KafkaOperationTimeout time.Duration
	UploadTimeout         time.Duration
	FlushMaxEvents        int
	MaxBufferedEvents     int // 0 (tests' zero value) = no overall cap
	FlushInterval         time.Duration
	S3Endpoint            string // empty → AWS default endpoint resolution
	S3Region              string
	Bucket                string
	AccessKeyID           string
	SecretAccessKey       string
	ForcePathStyle        bool

	// r8 retention (retention.go). RetentionDB.Password is a credential.
	RetentionEnabled  bool
	RetentionInterval time.Duration
	RetentionDB       retentionDB
}

// bucketPattern implements the S3 bucket-naming rules relevant here:
// 3–63 chars of lowercase letters, digits, '.', '-', starting and
// ending with a letter or digit.
var bucketPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
var ipLikePattern = regexp.MustCompile(`^\d+\.\d+\.\d+\.\d+$`)

// loadConfig reads and validates configuration. getenv is os.Getenv in
// production and a map lookup in tests. All validation problems are
// reported together. Error messages never contain credential values.
func loadConfig(getenv func(string) string) (config, error) {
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

	c := config{
		KafkaOperationTimeout: dur("KAFKA_OPERATION_TIMEOUT", defaultKafkaOpTimeout, minOperationTimeout, maxOperationTimeout),
		UploadTimeout:         dur("ARCHIVE_UPLOAD_TIMEOUT", defaultUploadTimeout, minOperationTimeout, maxOperationTimeout),
		FlushInterval:         dur("ARCHIVE_FLUSH_INTERVAL", defaultFlushInterval, minFlushInterval, maxFlushInterval),
		S3Region:              get("ARCHIVE_S3_REGION", defaultS3Region),
		Bucket:                get("ARCHIVE_BUCKET", defaultBucket),
		AccessKeyID:           get("ARCHIVE_S3_ACCESS_KEY_ID", ""),
		SecretAccessKey:       get("ARCHIVE_S3_SECRET_ACCESS_KEY", ""),
		ForcePathStyle:        defaultForcePathStyle,
	}

	switch c.Source = get("ARCHIVE_SOURCE", SourcePredictions); c.Source {
	case SourcePredictions, SourceGroundTruth:
	default:
		errs = append(errs, fmt.Errorf("ARCHIVE_SOURCE: %q is not %q or %q", c.Source, SourcePredictions, SourceGroundTruth))
	}

	for _, b := range strings.Split(get("KAFKA_BOOTSTRAP_SERVERS", defaultKafkaBootstrap), ",") {
		if b = strings.TrimSpace(b); b != "" {
			c.KafkaBootstrapServers = append(c.KafkaBootstrapServers, b)
		}
	}
	if len(c.KafkaBootstrapServers) == 0 {
		errs = append(errs, errors.New("KAFKA_BOOTSTRAP_SERVERS: no brokers given"))
	}

	c.FlushMaxEvents = defaultFlushMaxEvents
	if raw := get("ARCHIVE_FLUSH_MAX_EVENTS", ""); raw != "" {
		n, err := strconv.Atoi(raw)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("ARCHIVE_FLUSH_MAX_EVENTS: %q is not an integer", raw))
		case n < 1 || n > maxFlushMaxEvents:
			errs = append(errs, fmt.Errorf("ARCHIVE_FLUSH_MAX_EVENTS: %d is out of range [1, %d]", n, maxFlushMaxEvents))
		default:
			c.FlushMaxEvents = n
		}
	}

	c.MaxBufferedEvents = defaultMaxBufferedEvents
	if raw := get("ARCHIVE_MAX_BUFFERED_EVENTS", ""); raw != "" {
		n, err := strconv.Atoi(raw)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("ARCHIVE_MAX_BUFFERED_EVENTS: %q is not an integer", raw))
		case n < 1 || n > maxMaxBufferedEvents:
			errs = append(errs, fmt.Errorf("ARCHIVE_MAX_BUFFERED_EVENTS: %d is out of range [1, %d]", n, maxMaxBufferedEvents))
		default:
			c.MaxBufferedEvents = n
		}
	}

	if raw := get("ARCHIVE_S3_FORCE_PATH_STYLE", ""); raw != "" {
		v, err := strconv.ParseBool(raw)
		if err != nil {
			errs = append(errs, fmt.Errorf("ARCHIVE_S3_FORCE_PATH_STYLE: %q is not a boolean", raw))
		} else {
			c.ForcePathStyle = v
		}
	}

	if raw := get("ARCHIVE_S3_ENDPOINT", ""); raw != "" {
		ep, err := validateEndpoint(raw)
		if err != nil {
			errs = append(errs, fmt.Errorf("ARCHIVE_S3_ENDPOINT: %w", err))
		}
		c.S3Endpoint = ep
	}

	// r8 retention: on by default (decision Q18). Only tenants with an
	// explicit policy lose data, so this is safe; it needs the database
	// role fddp_archive_retention.
	c.RetentionEnabled = true
	if raw := get("ARCHIVE_RETENTION_ENABLED", ""); raw != "" {
		v, err := strconv.ParseBool(raw)
		if err != nil {
			errs = append(errs, fmt.Errorf("ARCHIVE_RETENTION_ENABLED: %q is not a boolean", raw))
		} else {
			c.RetentionEnabled = v
		}
	}
	c.RetentionInterval = dur("ARCHIVE_RETENTION_INTERVAL", defaultRetentionInterval, minRetentionInterval, maxRetentionInterval)
	c.RetentionDB = retentionDB{
		Host:     get("POSTGRES_HOST", "localhost"),
		Port:     get("POSTGRES_PORT", "5432"),
		User:     get("POSTGRES_USER", "fddp_archive_retention"),
		Password: getenv("POSTGRES_PASSWORD"),
		DBName:   get("POSTGRES_DB", "fddp"),
		Timeout:  c.KafkaOperationTimeout,
	}
	if p, err := strconv.Atoi(c.RetentionDB.Port); err != nil || p < 1 || p > 65535 {
		errs = append(errs, fmt.Errorf("POSTGRES_PORT: %q is not a port number", c.RetentionDB.Port))
	}
	if c.RetentionEnabled && c.RetentionDB.Password == "" {
		errs = append(errs, errors.New("POSTGRES_PASSWORD: required while ARCHIVE_RETENTION_ENABLED is true (role fddp_archive_retention)"))
	}

	if !bucketPattern.MatchString(c.Bucket) || strings.Contains(c.Bucket, "..") || ipLikePattern.MatchString(c.Bucket) {
		errs = append(errs, fmt.Errorf("ARCHIVE_BUCKET: %q is not a valid S3 bucket name", c.Bucket))
	}
	if c.S3Region == "" {
		errs = append(errs, errors.New("ARCHIVE_S3_REGION: must not be empty"))
	}
	if c.AccessKeyID == "" {
		errs = append(errs, errors.New("ARCHIVE_S3_ACCESS_KEY_ID: required"))
	}
	if c.SecretAccessKey == "" {
		errs = append(errs, errors.New("ARCHIVE_S3_SECRET_ACCESS_KEY: required"))
	}

	if len(errs) > 0 {
		return config{}, fmt.Errorf("archival-worker: invalid configuration: %w", errors.Join(errs...))
	}
	return c, nil
}

// validateEndpoint accepts only http(s)://host[:port] with no user
// info (credentials embedded in a URL would end up in logs/errors), no
// path, query or fragment. TLS is selected by the scheme: https → TLS.
func validateEndpoint(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("not a valid URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", errors.New("scheme must be http or https")
	}
	if u.User != nil {
		return "", errors.New("must not contain user info; set credentials via ARCHIVE_S3_ACCESS_KEY_ID / ARCHIVE_S3_SECRET_ACCESS_KEY")
	}
	if u.Host == "" || u.Hostname() == "" {
		return "", errors.New("missing host")
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("must not contain a path, query or fragment")
	}
	return u.Scheme + "://" + u.Host, nil
}

// topic, group and root are the Kafka topic, consumer group and object
// key root of the configured source.
func (c config) topic() string {
	if c.Source == SourceGroundTruth {
		return GroundTruthRawTopic
	}
	return PredictionsRawTopic
}

func (c config) group() string {
	if c.Source == SourceGroundTruth {
		return GroundTruthConsumerGroup
	}
	return ConsumerGroup
}

func (c config) sourceName() string {
	if c.Source == "" {
		return SourcePredictions
	}
	return c.Source
}

func (c config) root() string {
	if c.Source == SourceGroundTruth {
		return GroundTruthRoot
	}
	return ""
}

// summary is the only form of the configuration that may be logged. It
// deliberately omits AccessKeyID and SecretAccessKey.
func (c config) summary() string {
	ep := c.S3Endpoint
	if ep == "" {
		ep = "(aws default)"
	}
	ret := "retention=off"
	if c.RetentionEnabled {
		ret = fmt.Sprintf("retention=on retention_interval=%s retention_db=%s:%s/%s retention_db_user=%s",
			c.RetentionInterval, c.RetentionDB.Host, c.RetentionDB.Port, c.RetentionDB.DBName, c.RetentionDB.User)
	}
	return fmt.Sprintf("source=%s topic=%s group=%s brokers=%s bucket=%s region=%s endpoint=%s path_style=%t flush_max_events=%d max_buffered_events=%d flush_interval=%s %s",
		c.sourceName(), c.topic(), c.group(), strings.Join(c.KafkaBootstrapServers, ","), c.Bucket, c.S3Region, ep, c.ForcePathStyle, c.FlushMaxEvents, c.MaxBufferedEvents, c.FlushInterval, ret)
}
