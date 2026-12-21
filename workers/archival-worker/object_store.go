package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// ObjectStore is what the worker needs from object storage.
type ObjectStore interface {
	// Put writes body at key, replacing any object at that exact key.
	// Keys are deterministic (objectKey), so a replace is only ever a
	// replay of the same archival unit — never an unrelated object.
	Put(ctx context.Context, key string, body []byte) error
}

// s3Store is the S3-compatible ObjectStore (AWS SDK for Go v2). It works
// against AWS S3 and against MinIO (path-style addressing, custom
// endpoint) for local development.
type s3Store struct {
	client *s3.Client
	bucket string
	region string
}

// newS3Store builds the client from explicit configuration only. It does
// NOT use the SDK's default credential chain or shared config files:
// credentials come solely from ARCHIVE_S3_ACCESS_KEY_ID /
// ARCHIVE_S3_SECRET_ACCESS_KEY (decision D6). retryMaxAttempts <= 0 keeps
// the SDK default (3 attempts).
func newS3Store(cfg config, httpClient *http.Client, retryMaxAttempts int) *s3Store {
	accessKey, secretKey := cfg.AccessKeyID, cfg.SecretAccessKey
	opts := s3.Options{
		Region: cfg.S3Region,
		Credentials: aws.NewCredentialsCache(aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: accessKey, SecretAccessKey: secretKey, Source: "archival-worker environment"}, nil
		})),
		UsePathStyle: cfg.ForcePathStyle,
	}
	if httpClient != nil {
		// Assign only when non-nil: a nil *http.Client stored in the
		// SDK's interface-typed field would be a non-nil interface.
		opts.HTTPClient = httpClient
	}
	if cfg.S3Endpoint != "" {
		opts.BaseEndpoint = aws.String(cfg.S3Endpoint)
	}
	if retryMaxAttempts > 0 {
		opts.RetryMaxAttempts = retryMaxAttempts
	}
	return &s3Store{client: s3.New(opts), bucket: cfg.Bucket, region: cfg.S3Region}
}

// EnsureBucket idempotently guarantees the bucket exists: an existing
// bucket (and every object in it) is left untouched; a missing one is
// created. Returns created=true only if this call created it.
func (s *s3Store) EnsureBucket(ctx context.Context) (created bool, err error) {
	_, err = s.client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(s.bucket)})
	if err == nil {
		return false, nil
	}
	if !isNotFound(err) {
		return false, fmt.Errorf("check bucket %q: %w", s.bucket, err)
	}
	in := &s3.CreateBucketInput{Bucket: aws.String(s.bucket)}
	if s.region != "" && s.region != "us-east-1" {
		in.CreateBucketConfiguration = &types.CreateBucketConfiguration{LocationConstraint: types.BucketLocationConstraint(s.region)}
	}
	if _, err := s.client.CreateBucket(ctx, in); err != nil {
		var owned *types.BucketAlreadyOwnedByYou
		if errors.As(err, &owned) {
			return false, nil // created concurrently by another worker
		}
		return false, fmt.Errorf("create bucket %q: %w", s.bucket, err)
	}
	return true, nil
}

func (s *s3Store) Put(ctx context.Context, key string, body []byte) error {
	_, err := s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        aws.String(s.bucket),
		Key:           aws.String(key),
		Body:          bytes.NewReader(body),
		ContentLength: aws.Int64(int64(len(body))),
		ContentType:   aws.String("application/vnd.apache.parquet"),
	})
	if err != nil {
		return fmt.Errorf("put object %q: %w", key, err)
	}
	return nil
}

// ListKeys returns every key under prefix (r8 retention), following
// continuation tokens. An empty prefix is refused: the purge must never
// list the whole bucket.
func (s *s3Store) ListKeys(ctx context.Context, prefix string) ([]string, error) {
	if prefix == "" {
		return nil, errors.New("list keys: empty prefix refused")
	}
	var keys []string
	var token *string
	for {
		out, err := s.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
			Bucket:            aws.String(s.bucket),
			Prefix:            aws.String(prefix),
			ContinuationToken: token,
		})
		if err != nil {
			return nil, fmt.Errorf("list objects under %q: %w", prefix, err)
		}
		for _, o := range out.Contents {
			if o.Key != nil {
				keys = append(keys, *o.Key)
			}
		}
		if !aws.ToBool(out.IsTruncated) || out.NextContinuationToken == nil {
			return keys, nil
		}
		token = out.NextContinuationToken
	}
}

// Delete removes one object (r8 retention). Deleting a missing key is
// not an error in S3.
func (s *s3Store) Delete(ctx context.Context, key string) error {
	if _, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	}); err != nil {
		return fmt.Errorf("delete object %q: %w", key, err)
	}
	return nil
}

func isNotFound(err error) bool {
	var nf *types.NotFound
	if errors.As(err, &nf) {
		return true
	}
	var nsb *types.NoSuchBucket
	if errors.As(err, &nsb) {
		return true
	}
	var re *smithyhttp.ResponseError
	if errors.As(err, &re) && re.HTTPStatusCode() == http.StatusNotFound {
		return true
	}
	var ae smithy.APIError
	return errors.As(err, &ae) && (ae.ErrorCode() == "NotFound" || ae.ErrorCode() == "NoSuchBucket")
}
