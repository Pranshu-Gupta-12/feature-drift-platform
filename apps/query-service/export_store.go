package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// fileStore holds the export files (Task 39C, ADR-0031): a private bucket,
// read back only through this service.
type fileStore interface {
	Put(ctx context.Context, key string, body []byte) error
	// Open returns the file (the caller closes it) and its size, or
	// found=false when it does not exist.
	Open(ctx context.Context, key string) (body io.ReadCloser, size int64, found bool, err error)
	// Delete succeeds when the file is already gone.
	Delete(ctx context.Context, key string) error
}

// s3Store is the S3-compatible fileStore, with explicit credentials only
// (never the SDK's default chain), as in the other services.
type s3Store struct {
	client *s3.Client
	bucket string
	region string
}

func newS3Store(c exportConfig) *s3Store {
	id, secret := c.AccessKeyID, c.SecretAccessKey
	o := s3.Options{
		Region: c.S3Region,
		Credentials: aws.NewCredentialsCache(aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: id, SecretAccessKey: secret, Source: "query-service environment"}, nil
		})),
		UsePathStyle: c.ForcePathStyle,
		HTTPClient:   &http.Client{Timeout: 2 * time.Minute},
	}
	if c.S3Endpoint != "" {
		o.BaseEndpoint = aws.String(c.S3Endpoint)
	}
	return &s3Store{client: s3.New(o), bucket: c.Bucket, region: c.S3Region}
}

// EnsureBucket creates the bucket if it is missing and leaves an existing
// one untouched.
func (s *s3Store) EnsureBucket(ctx context.Context) error {
	_, err := s.client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(s.bucket)})
	if err == nil {
		return nil
	}
	if !isNotFound(err) {
		return fmt.Errorf("check bucket %q: %w", s.bucket, err)
	}
	in := &s3.CreateBucketInput{Bucket: aws.String(s.bucket)}
	if s.region != "us-east-1" {
		in.CreateBucketConfiguration = &types.CreateBucketConfiguration{LocationConstraint: types.BucketLocationConstraint(s.region)}
	}
	if _, err := s.client.CreateBucket(ctx, in); err != nil {
		var owned *types.BucketAlreadyOwnedByYou // the API and the worker may start together
		if !errors.As(err, &owned) {
			return fmt.Errorf("create bucket %q: %w", s.bucket, err)
		}
	}
	return nil
}

func (s *s3Store) Put(ctx context.Context, key string, body []byte) error {
	_, err := s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(s.bucket), Key: aws.String(key), Body: bytes.NewReader(body),
		ContentLength: aws.Int64(int64(len(body))), ContentType: aws.String(csvContentType),
	})
	if err != nil {
		return fmt.Errorf("put export file: %w", err)
	}
	return nil
}

func (s *s3Store) Open(ctx context.Context, key string) (io.ReadCloser, int64, bool, error) {
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)})
	if err != nil {
		if isNotFound(err) {
			return nil, 0, false, nil
		}
		return nil, 0, false, fmt.Errorf("open export file: %w", err)
	}
	return out.Body, aws.ToInt64(out.ContentLength), true, nil
}

func (s *s3Store) Delete(ctx context.Context, key string) error {
	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)})
	if err != nil && !isNotFound(err) {
		return fmt.Errorf("delete export file: %w", err)
	}
	return nil
}

func isNotFound(err error) bool {
	var re *smithyhttp.ResponseError
	return errors.As(err, &re) && re.HTTPStatusCode() == http.StatusNotFound
}
