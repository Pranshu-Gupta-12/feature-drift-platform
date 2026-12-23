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

// Task 39C (ADR-0031): drift export settings. Off by default: without
// DRIFT_EXPORT_ENABLED the three operations answer 503, and without
// DRIFT_EXPORT_WORKER_ENABLED no file is written.
//
//	QUERY_API_ENABLED                      default true; false runs only the worker
//	DRIFT_EXPORT_ENABLED                   the three API operations (default false)
//	DRIFT_EXPORT_WORKER_ENABLED            the worker (default false)
//	DRIFT_EXPORT_BUCKET                    default fddp-exports (its own private bucket)
//	S3_ENDPOINT / S3_REGION / S3_ACCESS_KEY_ID / S3_SECRET_ACCESS_KEY / S3_FORCE_PATH_STYLE
//	DRIFT_EXPORT_POSTGRES_USER/PASSWORD    the worker's login (default fddp_drift_exporter)
//	DRIFT_EXPORT_TIMESCALE_USER/PASSWORD   its metrics login (default fddp_metrics_exporter)
//	DRIFT_EXPORT_MAX_ROWS                  1 to 1000000, default 250000
//	DRIFT_EXPORT_LEASE                     10s to 1h, default 10m: a job running longer is taken over
//	DRIFT_EXPORT_POLL_INTERVAL             default 2s
type exportConfig struct {
	QueryAPI, API, Worker bool

	Bucket, S3Endpoint, S3Region string
	AccessKeyID, SecretAccessKey string // credentials: never logged
	ForcePathStyle               bool

	WorkerDB, WorkerTSDB dbConfig
	MaxRows              int
	Lease, Poll          time.Duration
}

var bucketPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

// exportConfigFromEnv reports every problem together, naming the setting
// and never a credential's value.
func exportConfigFromEnv(getenv func(string) string) (exportConfig, error) {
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
	duration := func(k string, def, lo, hi time.Duration) time.Duration {
		d, err := time.ParseDuration(get(k, def.String()))
		if err != nil || d < lo || d > hi {
			errs = append(errs, fmt.Errorf("%s must be a duration from %s to %s", k, lo, hi))
		}
		return d
	}
	c := exportConfig{
		QueryAPI: boolean("QUERY_API_ENABLED", true),
		API:      boolean("DRIFT_EXPORT_ENABLED", false),
		Worker:   boolean("DRIFT_EXPORT_WORKER_ENABLED", false),
	}
	if !c.QueryAPI && c.API {
		errs = append(errs, errors.New("DRIFT_EXPORT_ENABLED needs QUERY_API_ENABLED"))
	}
	if !c.QueryAPI && !c.Worker {
		errs = append(errs, errors.New("nothing to run: QUERY_API_ENABLED and DRIFT_EXPORT_WORKER_ENABLED are both false"))
	}
	if !c.API && !c.Worker {
		return c, errors.Join(errs...)
	}

	c.Bucket = get("DRIFT_EXPORT_BUCKET", "fddp-exports")
	if !bucketPattern.MatchString(c.Bucket) {
		errs = append(errs, errors.New("DRIFT_EXPORT_BUCKET is not a valid bucket name"))
	}
	if c.S3Endpoint = get("S3_ENDPOINT", ""); c.S3Endpoint != "" {
		u, err := url.Parse(c.S3Endpoint)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || strings.Trim(u.Path, "/") != "" {
			errs = append(errs, errors.New("S3_ENDPOINT must be an http(s) origin without credentials or a path"))
		}
		c.S3Endpoint = strings.TrimRight(c.S3Endpoint, "/")
	}
	c.S3Region = get("S3_REGION", "us-east-1")
	c.ForcePathStyle = boolean("S3_FORCE_PATH_STYLE", c.S3Endpoint != "")
	c.AccessKeyID, c.SecretAccessKey = get("S3_ACCESS_KEY_ID", ""), get("S3_SECRET_ACCESS_KEY", "")
	if c.AccessKeyID == "" || c.SecretAccessKey == "" {
		errs = append(errs, errors.New("S3_ACCESS_KEY_ID and S3_SECRET_ACCESS_KEY are required for drift exports"))
	}
	if c.Worker {
		c.WorkerDB = dbConfig{
			Host: get("POSTGRES_HOST", "localhost"), Port: get("POSTGRES_PORT", "5432"), DBName: get("POSTGRES_DB", "fddp"),
			User: get("DRIFT_EXPORT_POSTGRES_USER", "fddp_drift_exporter"), Password: getenv("DRIFT_EXPORT_POSTGRES_PASSWORD"),
		}
		c.WorkerTSDB = dbConfig{
			Host: get("TIMESCALE_HOST", "localhost"), Port: get("TIMESCALE_PORT", "5433"), DBName: get("TIMESCALE_DB", "fddp_metrics"),
			User: get("DRIFT_EXPORT_TIMESCALE_USER", "fddp_metrics_exporter"), Password: getenv("DRIFT_EXPORT_TIMESCALE_PASSWORD"),
		}
		n, err := strconv.Atoi(get("DRIFT_EXPORT_MAX_ROWS", "250000"))
		if err != nil || n < 1 || n > 1_000_000 {
			errs = append(errs, errors.New("DRIFT_EXPORT_MAX_ROWS must be an integer from 1 to 1000000"))
		}
		c.MaxRows = n
		c.Lease = duration("DRIFT_EXPORT_LEASE", 10*time.Minute, 10*time.Second, time.Hour)
		c.Poll = duration("DRIFT_EXPORT_POLL_INTERVAL", 2*time.Second, 10*time.Millisecond, time.Minute)
	}
	return c, errors.Join(errs...)
}
