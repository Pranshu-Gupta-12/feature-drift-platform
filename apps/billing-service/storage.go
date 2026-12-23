package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// archiveRoots are where the archival worker puts a tenant's raw data:
// predictions at the bucket's root, labels under ground_truth/ (ADR-0002,
// ADR-0017).
var archiveRoots = []string{"", "ground_truth/"}

func tenantPrefixes(tenantID string) []string {
	out := make([]string, 0, len(archiveRoots))
	for _, root := range archiveRoots {
		out = append(out, root+"tenant_id="+tenantID+"/")
	}
	return out
}

// sizer adds up object sizes under a prefix.
type sizer interface {
	Size(ctx context.Context, prefix string) (int64, error)
}

// s3Store lists the raw archive with explicit credentials only, never the
// SDK's default chain or shared config files.
type s3Store struct {
	client *s3.Client
	bucket string
}

func newS3Store(cfg config) *s3Store {
	creds := aws.Credentials{AccessKeyID: cfg.AccessKeyID, SecretAccessKey: cfg.SecretAccessKey, Source: "billing-service environment"}
	opts := s3.Options{
		Region: cfg.S3Region,
		Credentials: aws.NewCredentialsCache(aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return creds, nil
		})),
		UsePathStyle: cfg.ForcePathStyle,
		HTTPClient:   &http.Client{Timeout: cfg.S3Timeout},
	}
	if cfg.S3Endpoint != "" {
		opts.BaseEndpoint = aws.String(cfg.S3Endpoint)
	}
	return &s3Store{client: s3.New(opts), bucket: cfg.Bucket}
}

func (s *s3Store) Size(ctx context.Context, prefix string) (int64, error) {
	var total int64
	pages := s3.NewListObjectsV2Paginator(s.client, &s3.ListObjectsV2Input{Bucket: aws.String(s.bucket), Prefix: aws.String(prefix)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return 0, fmt.Errorf("list %q: %w", prefix, err)
		}
		for _, o := range page.Contents {
			total += aws.ToInt64(o.Size)
		}
	}
	return total, nil
}

// storageMeasurer records the size of every tenant's raw archive: at
// startup, then once a day (or every interval, when set).
type storageMeasurer struct {
	db       meterFuncs
	files    sizer
	hour     int
	interval time.Duration
	now      func() time.Time
	sleep    func(ctx context.Context, d time.Duration) error
	logf     func(format string, args ...any)
}

func newStorageMeasurer(cfg config, db meterFuncs, files sizer) *storageMeasurer {
	return &storageMeasurer{db: db, files: files, hour: cfg.StorageHour, interval: cfg.StorageInterval,
		now: time.Now, sleep: sleepCtx, logf: log.Printf}
}

func (s *storageMeasurer) run(ctx context.Context) error {
	for ctx.Err() == nil {
		s.measureAll(ctx)
		if s.sleep(ctx, s.untilNext(s.now())) != nil {
			return nil
		}
	}
	return nil
}

// untilNext is the wait until the next measurement.
func (s *storageMeasurer) untilNext(now time.Time) time.Duration {
	if s.interval > 0 {
		return s.interval
	}
	now = now.UTC()
	next := time.Date(now.Year(), now.Month(), now.Day(), s.hour, 0, 0, 0, time.UTC)
	if !next.After(now) {
		next = next.AddDate(0, 0, 1)
	}
	return next.Sub(now)
}

// measureAll measures every tenant. A tenant that cannot be measured keeps
// its last value; the others are still measured.
func (s *storageMeasurer) measureAll(ctx context.Context) {
	tenants, err := s.db.Tenants(ctx)
	if err != nil {
		s.logf("billing-service: storage: list tenants: %s", errorClass(err))
		return
	}
	failed := 0
	for _, t := range tenants {
		if ctx.Err() != nil {
			return
		}
		if err := s.measure(ctx, t); err != nil {
			failed++
			s.logf("billing-service: storage: tenant %s not measured, its last value stays: %s", t, errorClass(err))
		}
	}
	s.logf("billing-service: storage: measured %d tenant(s), %d failed", len(tenants)-failed, failed)
}

func (s *storageMeasurer) measure(ctx context.Context, tenantID string) error {
	var total int64
	for _, prefix := range tenantPrefixes(tenantID) {
		n, err := s.files.Size(ctx, prefix)
		if err != nil {
			return err
		}
		total += n
	}
	return s.db.RecordStorage(ctx, tenantID, total)
}
