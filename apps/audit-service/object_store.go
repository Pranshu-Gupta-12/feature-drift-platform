package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// maxObjectBytes bounds how much of an existing object the relay reads
// when checking it. Payloads are at most 64 KiB (packages/audit); a
// larger object at an audit key is by definition not ours.
const maxObjectBytes = 64*1024 + 1

// sha256MetadataKey is the user-metadata key holding the payload digest
// (x-amz-meta-sha256).
const sha256MetadataKey = "sha256"

// ObjectStore is what the relay needs from object storage.
type ObjectStore interface {
	// Get returns the object's bytes, or found=false if it does not exist.
	Get(ctx context.Context, key string) (body []byte, found bool, err error)
	// Put writes body at key with the given digest as metadata.
	Put(ctx context.Context, key string, body []byte, sha256Hex string) error
}

// s3Store is the S3-compatible ObjectStore (AWS SDK for Go v2), the same
// construction as workers/archival-worker: explicit credentials only,
// never the SDK's default chain or shared config files.
type s3Store struct {
	client *s3.Client
	bucket string
	region string
}

func newS3Store(cfg config, httpClient *http.Client, retryMaxAttempts int) *s3Store {
	accessKey, secretKey := cfg.AccessKeyID, cfg.SecretAccessKey
	opts := s3.Options{
		Region: cfg.S3Region,
		Credentials: aws.NewCredentialsCache(aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: accessKey, SecretAccessKey: secretKey, Source: "audit-service environment"}, nil
		})),
		UsePathStyle: cfg.ForcePathStyle,
	}
	if httpClient != nil {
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

// EnsureBucket creates the bucket if it is missing and leaves an existing
// one (and its objects) untouched.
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
			return false, nil
		}
		return false, fmt.Errorf("create bucket %q: %w", s.bucket, err)
	}
	return true, nil
}

func (s *s3Store) Get(ctx context.Context, key string) ([]byte, bool, error) {
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)})
	if err != nil {
		if isNotFound(err) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("get object: %w", err)
	}
	defer out.Body.Close()
	body, err := io.ReadAll(io.LimitReader(out.Body, maxObjectBytes))
	if err != nil {
		return nil, false, fmt.Errorf("read object: %w", err)
	}
	return body, true, nil
}

func (s *s3Store) Put(ctx context.Context, key string, body []byte, sha256Hex string) error {
	_, err := s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        aws.String(s.bucket),
		Key:           aws.String(key),
		Body:          bytes.NewReader(body),
		ContentLength: aws.Int64(int64(len(body))),
		ContentType:   aws.String("application/json"),
		Metadata:      map[string]string{sha256MetadataKey: sha256Hex},
	})
	if err != nil {
		return fmt.Errorf("put object: %w", err)
	}
	return nil
}

func isNotFound(err error) bool {
	var nf *types.NotFound
	if errors.As(err, &nf) {
		return true
	}
	var nsk *types.NoSuchKey
	if errors.As(err, &nsk) {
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
	return errors.As(err, &ae) && (ae.ErrorCode() == "NotFound" || ae.ErrorCode() == "NoSuchKey" || ae.ErrorCode() == "NoSuchBucket")
}

// fileStore is what the Task 36 export worker and API need: whole export
// files (JSON Lines), streamed back on download, deleted after 7 days.
type fileStore interface {
	PutFile(ctx context.Context, key string, body []byte, contentType string) error
	Open(ctx context.Context, key string) (io.ReadCloser, int64, bool, error)
	Delete(ctx context.Context, key string) error
}

func (s *s3Store) PutFile(ctx context.Context, key string, body []byte, contentType string) error {
	_, err := s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(s.bucket), Key: aws.String(key), Body: bytes.NewReader(body),
		ContentLength: aws.Int64(int64(len(body))), ContentType: aws.String(contentType),
	})
	if err != nil {
		return fmt.Errorf("put export file: %w", err)
	}
	return nil
}

// Open returns the object's body (the caller closes it) and its size, or
// found=false when it does not exist.
func (s *s3Store) Open(ctx context.Context, key string) (io.ReadCloser, int64, bool, error) {
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)})
	if err != nil {
		if isNotFound(err) {
			return nil, 0, false, nil
		}
		return nil, 0, false, fmt.Errorf("open export file: %w", err)
	}
	var size int64
	if out.ContentLength != nil {
		size = *out.ContentLength
	}
	return out.Body, size, true, nil
}

func (s *s3Store) Delete(ctx context.Context, key string) error {
	if _, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)}); err != nil && !isNotFound(err) {
		return fmt.Errorf("delete export file: %w", err)
	}
	return nil
}
