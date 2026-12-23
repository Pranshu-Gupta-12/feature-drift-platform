package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// uploadPrefix holds every uploaded file: uploads/<tenant>/<file id>.<csv|parquet>.
const uploadPrefix = "uploads/"

var (
	errFileMissing = errors.New("the uploaded file does not exist")
	errFileChanged = errors.New("the uploaded file changed after it was registered")
)

// uploadStore is what batch upload needs from object storage.
type uploadStore interface {
	// UploadLink signs a PUT of exactly size bytes to key, valid for ttl.
	UploadLink(ctx context.Context, key string, size int64, ttl time.Duration) (string, error)
	Head(ctx context.Context, key string) (size int64, etag string, err error)
	// Download copies the object to w if it is still the version etag.
	Download(ctx context.Context, key, etag string, w io.Writer) error
	Delete(ctx context.Context, key string) error
	// Purge deletes every uploaded file last written before cutoff.
	Purge(ctx context.Context, cutoff time.Time) (int, error)
}

// s3Store is the S3-compatible uploadStore, with explicit credentials only
// (never the SDK's default chain or shared config files).
type s3Store struct {
	client *s3.Client
	signer *s3.PresignClient // signs for the address customers use
	bucket string
	region string
}

func newS3Store(c batchConfig) *s3Store {
	creds := aws.Credentials{AccessKeyID: c.AccessKeyID, SecretAccessKey: c.SecretAccessKey, Source: "ingestion-service environment"}
	options := func(endpoint string) s3.Options {
		o := s3.Options{
			Region: c.S3Region,
			Credentials: aws.NewCredentialsCache(aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
				return creds, nil
			})),
			UsePathStyle: c.ForcePathStyle,
			HTTPClient:   &http.Client{Timeout: 5 * time.Minute},
		}
		if endpoint != "" {
			o.BaseEndpoint = aws.String(endpoint)
		}
		return o
	}
	return &s3Store{
		client: s3.New(options(c.S3Endpoint)), signer: s3.NewPresignClient(s3.New(options(c.S3PublicEndpoint))),
		bucket: c.Bucket, region: c.S3Region,
	}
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
		var owned *types.BucketAlreadyOwnedByYou
		if errors.As(err, &owned) {
			return nil
		}
		return fmt.Errorf("create bucket %q: %w", s.bucket, err)
	}
	return nil
}

func (s *s3Store) UploadLink(ctx context.Context, key string, size int64, ttl time.Duration) (string, error) {
	req, err := s.signer.PresignPutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(s.bucket), Key: aws.String(key), ContentLength: aws.Int64(size),
	}, s3.WithPresignExpires(ttl))
	if err != nil {
		return "", fmt.Errorf("sign upload link: %w", err)
	}
	return req.URL, nil
}

func (s *s3Store) Head(ctx context.Context, key string) (int64, string, error) {
	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)})
	if err != nil {
		if isNotFound(err) {
			return 0, "", errFileMissing
		}
		return 0, "", fmt.Errorf("head object: %w", err)
	}
	return aws.ToInt64(out.ContentLength), aws.ToString(out.ETag), nil
}

func (s *s3Store) Download(ctx context.Context, key, etag string, w io.Writer) error {
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key), IfMatch: aws.String(etag)})
	if err != nil {
		if isNotFound(err) {
			return errFileMissing
		}
		var re *smithyhttp.ResponseError
		if errors.As(err, &re) && re.HTTPStatusCode() == http.StatusPreconditionFailed {
			return errFileChanged
		}
		return fmt.Errorf("get object: %w", err)
	}
	defer out.Body.Close()
	if _, err := io.Copy(w, out.Body); err != nil {
		return fmt.Errorf("read object: %w", err)
	}
	return nil
}

func (s *s3Store) Delete(ctx context.Context, key string) error {
	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)})
	if err != nil && !isNotFound(err) {
		return fmt.Errorf("delete object: %w", err)
	}
	return nil
}

func (s *s3Store) Purge(ctx context.Context, cutoff time.Time) (int, error) {
	n := 0
	pages := s3.NewListObjectsV2Paginator(s.client, &s3.ListObjectsV2Input{Bucket: aws.String(s.bucket), Prefix: aws.String(uploadPrefix)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return n, fmt.Errorf("list objects: %w", err)
		}
		for _, o := range page.Contents {
			key := aws.ToString(o.Key)
			if o.LastModified == nil || !o.LastModified.Before(cutoff) || !strings.HasPrefix(key, uploadPrefix) {
				continue
			}
			if err := s.Delete(ctx, key); err != nil {
				return n, err
			}
			n++
		}
	}
	return n, nil
}

func isNotFound(err error) bool {
	var re *smithyhttp.ResponseError
	if errors.As(err, &re) && re.HTTPStatusCode() == http.StatusNotFound {
		return true
	}
	var ae smithy.APIError
	return errors.As(err, &ae) && (ae.ErrorCode() == "NotFound" || ae.ErrorCode() == "NoSuchKey" || ae.ErrorCode() == "NoSuchBucket")
}
