package main

import (
	"context"
	"strings"
	"testing"
)

// These use the REAL AWS SDK v2 client against the in-process S3 fake
// (simulated object storage, see helpers_test.go).

func TestS3_BucketCreatedWhenAbsentAndExistingLeftUntouched(t *testing.T) {
	f := newFakeS3(t)
	s := newS3Store(fakeS3Config(f), nil, 1)
	ctx := context.Background()
	created, err := s.EnsureBucket(ctx)
	if err != nil || !created {
		t.Fatalf("first EnsureBucket: created=%v err=%v", created, err)
	}
	if err := s.Put(ctx, "tenant_id="+tenantA+"/date=2026-10-04/existing.parquet", []byte("keep me")); err != nil {
		t.Fatal(err)
	}
	created, err = s.EnsureBucket(ctx)
	if err != nil || created {
		t.Fatalf("second EnsureBucket: created=%v err=%v (existing bucket must be accepted)", created, err)
	}
	if string(f.objects("fddp-raw-predictions")["tenant_id="+tenantA+"/date=2026-10-04/existing.parquet"]) != "keep me" {
		t.Fatal("existing object was disturbed")
	}
	if f.authHeaders == 0 {
		t.Fatal("requests were not SigV4-signed")
	}
}

func TestS3_PutSuccessAndFailure(t *testing.T) {
	f := newFakeS3(t)
	s := newS3Store(fakeS3Config(f), nil, 1)
	ctx := context.Background()
	if _, err := s.EnsureBucket(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(ctx, "k1", []byte("v1")); err != nil {
		t.Fatal(err)
	}
	if string(f.objects("fddp-raw-predictions")["k1"]) != "v1" {
		t.Fatal("object not stored")
	}
	f.failPuts = -1
	err := s.Put(ctx, "k2", []byte("v2"))
	if err == nil {
		t.Fatal("expected upload failure")
	}
	for _, sec := range []string{testAccessKey, testSecretKey} {
		if strings.Contains(err.Error(), sec) {
			t.Fatalf("error leaks credential: %v", err)
		}
	}
}

func TestS3_BucketCheckFailureIsAnError(t *testing.T) {
	f := newFakeS3(t)
	f.srv.Close() // storage unreachable
	cfg := fakeS3Config(f)
	_, err := newS3Store(cfg, nil, 1).EnsureBucket(context.Background())
	if err == nil {
		t.Fatal("expected startup bucket check to fail")
	}
}
