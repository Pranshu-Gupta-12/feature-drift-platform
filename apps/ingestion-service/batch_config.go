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

// Task 38 (ADR-0028): batch upload settings. Off by default: without
// BATCH_UPLOAD_ENABLED the three operations answer 503, and without
// BATCH_UPLOAD_WORKER_ENABLED no file is processed.
//
//	INGEST_API_ENABLED                    default true; false runs only the worker
//	BATCH_UPLOAD_ENABLED                  the three API operations (default false)
//	BATCH_UPLOAD_WORKER_ENABLED           the worker (default false)
//	BATCH_UPLOAD_BUCKET                   default fddp-batch-uploads (its own bucket)
//	ARCHIVE_BUCKET                        where the archival worker keeps rows (default fddp-raw-predictions), shown as archive_prefix
//	S3_ENDPOINT / S3_REGION / S3_ACCESS_KEY_ID / S3_SECRET_ACCESS_KEY / S3_FORCE_PATH_STYLE
//	BATCH_UPLOAD_S3_PUBLIC_ENDPOINT       the store's address as customers reach it (default S3_ENDPOINT)
//	BATCH_UPLOAD_LINK_TTL                 1m to 1h, default 15m
//	BATCH_UPLOAD_MAX_BYTES                default 104857600 (100 MiB), at most 1 GiB
//	BATCH_UPLOAD_MAX_ROWS                 default 1000000
//	BATCH_UPLOAD_MAX_OPEN_JOBS            unfinished files per workspace, default 10
//	BATCH_UPLOAD_POSTGRES_USER/PASSWORD   the worker's login (default fddp_batch_upload)
//	BATCH_UPLOAD_LEASE                    10s to 1h, default 2m: a silent worker's job is taken over
//	BATCH_UPLOAD_BLOCK_ROWS               1 to 5000, default 500: rows sent between two saves of progress
//	BATCH_UPLOAD_POLL_INTERVAL            default 2s
type batchConfig struct {
	IngestAPI, API, Worker bool

	Bucket, ArchiveBucket, S3Endpoint, S3PublicEndpoint, S3Region string
	AccessKeyID, SecretAccessKey                                  string // credentials: never logged
	ForcePathStyle                                                bool

	LinkTTL     time.Duration
	MaxBytes    int64
	MaxRows     int64
	MaxOpenJobs int

	WorkerDB  dbConfig
	Lease     time.Duration
	BlockRows int
	Poll      time.Duration
}

var bucketPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

// batchConfigFromEnv reports every problem together, naming the setting
// and never a credential's value.
func batchConfigFromEnv(getenv func(string) string) (batchConfig, error) {
	var errs []error
	get := func(k, def string) string {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			return v
		}
		return def
	}
	boolean := func(k string, def bool) bool {
		v, err := strconv.ParseBool(get(k, strconv.FormatBool(def)))
		if err != nil {
			errs = append(errs, fmt.Errorf("%s must be a boolean", k))
		}
		return v
	}
	integer := func(k string, def, lo, hi int64) int64 {
		n, err := strconv.ParseInt(get(k, strconv.FormatInt(def, 10)), 10, 64)
		if err != nil || n < lo || n > hi {
			errs = append(errs, fmt.Errorf("%s must be an integer from %d to %d", k, lo, hi))
		}
		return n
	}
	duration := func(k string, def, lo, hi time.Duration) time.Duration {
		d, err := time.ParseDuration(get(k, def.String()))
		if err != nil || d < lo || d > hi {
			errs = append(errs, fmt.Errorf("%s must be a duration from %s to %s", k, lo, hi))
		}
		return d
	}
	endpoint := func(k, def string) string {
		v := get(k, def)
		if v == "" {
			return ""
		}
		u, err := url.Parse(v)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || strings.Trim(u.Path, "/") != "" {
			errs = append(errs, fmt.Errorf("%s must be an http(s) origin without credentials or a path", k))
		}
		return strings.TrimRight(v, "/")
	}

	c := batchConfig{
		IngestAPI: boolean("INGEST_API_ENABLED", true),
		API:       boolean("BATCH_UPLOAD_ENABLED", false),
		Worker:    boolean("BATCH_UPLOAD_WORKER_ENABLED", false),
	}
	if !c.IngestAPI && c.API {
		errs = append(errs, errors.New("BATCH_UPLOAD_ENABLED needs INGEST_API_ENABLED"))
	}
	if !c.IngestAPI && !c.Worker {
		errs = append(errs, errors.New("nothing to run: INGEST_API_ENABLED and BATCH_UPLOAD_WORKER_ENABLED are both false"))
	}
	if !c.API && !c.Worker {
		return c, errors.Join(errs...)
	}

	c.Bucket = get("BATCH_UPLOAD_BUCKET", "fddp-batch-uploads")
	if !bucketPattern.MatchString(c.Bucket) {
		errs = append(errs, errors.New("BATCH_UPLOAD_BUCKET is not a valid bucket name"))
	}
	c.ArchiveBucket = get("ARCHIVE_BUCKET", "fddp-raw-predictions")
	if !bucketPattern.MatchString(c.ArchiveBucket) {
		errs = append(errs, errors.New("ARCHIVE_BUCKET is not a valid bucket name"))
	}
	c.S3Endpoint = endpoint("S3_ENDPOINT", "")
	c.S3PublicEndpoint = endpoint("BATCH_UPLOAD_S3_PUBLIC_ENDPOINT", c.S3Endpoint)
	c.S3Region = get("S3_REGION", "us-east-1")
	c.ForcePathStyle = boolean("S3_FORCE_PATH_STYLE", c.S3Endpoint != "")
	c.AccessKeyID, c.SecretAccessKey = get("S3_ACCESS_KEY_ID", ""), get("S3_SECRET_ACCESS_KEY", "")
	if c.AccessKeyID == "" || c.SecretAccessKey == "" {
		errs = append(errs, errors.New("S3_ACCESS_KEY_ID and S3_SECRET_ACCESS_KEY are required for batch upload"))
	}
	c.LinkTTL = duration("BATCH_UPLOAD_LINK_TTL", 15*time.Minute, time.Minute, time.Hour)
	c.MaxBytes = integer("BATCH_UPLOAD_MAX_BYTES", 100<<20, 1, 1<<30)
	c.MaxRows = integer("BATCH_UPLOAD_MAX_ROWS", 1_000_000, 1, 100_000_000)
	c.MaxOpenJobs = int(integer("BATCH_UPLOAD_MAX_OPEN_JOBS", 10, 1, 1000))
	if c.Worker {
		c.WorkerDB = dbConfig{
			Host: get("POSTGRES_HOST", "localhost"), Port: get("POSTGRES_PORT", "5432"), DBName: get("POSTGRES_DB", "fddp"),
			User: get("BATCH_UPLOAD_POSTGRES_USER", "fddp_batch_upload"), Password: getenv("BATCH_UPLOAD_POSTGRES_PASSWORD"),
		}
		c.Lease = duration("BATCH_UPLOAD_LEASE", 2*time.Minute, 10*time.Second, time.Hour)
		c.BlockRows = int(integer("BATCH_UPLOAD_BLOCK_ROWS", 500, 1, 5000))
		c.Poll = duration("BATCH_UPLOAD_POLL_INTERVAL", 2*time.Second, 10*time.Millisecond, time.Minute)
	}
	return c, errors.Join(errs...)
}
