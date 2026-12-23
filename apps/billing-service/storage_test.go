package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

type fakeSizer map[string]int64

func (f fakeSizer) Size(_ context.Context, prefix string) (int64, error) {
	if n, ok := f[prefix]; ok && n < 0 {
		return 0, errors.New("storage down")
	}
	return f[prefix], nil
}

func testMeasurer(cfg config, db meterFuncs, files sizer) (*storageMeasurer, *strings.Builder) {
	log := &strings.Builder{}
	s := newStorageMeasurer(cfg, db, files)
	s.logf = func(f string, a ...any) { fmt.Fprintf(log, f+"\n", a...) }
	return s, log
}

func TestStorage_AddsPredictionsAndLabelsPerTenant(t *testing.T) {
	db := newFakeFuncs(tenantA, tenantB)
	s, _ := testMeasurer(config{}, db, fakeSizer{
		"tenant_id=" + tenantA + "/":              100,
		"ground_truth/tenant_id=" + tenantA + "/": 11,
	})
	s.measureAll(context.Background())
	if want := map[string]int64{tenantA: 111, tenantB: 0}; !reflect.DeepEqual(db.storage, want) {
		t.Fatalf("storage %v", db.storage)
	}
}

func TestStorage_FailureKeepsTheLastValue(t *testing.T) {
	db := newFakeFuncs(tenantA, tenantB)
	db.storage[tenantA] = 42
	s, log := testMeasurer(config{}, db, fakeSizer{
		"tenant_id=" + tenantA + "/":              100,
		"ground_truth/tenant_id=" + tenantA + "/": -1,
		"tenant_id=" + tenantB + "/":              7,
	})
	s.measureAll(context.Background())
	if want := map[string]int64{tenantA: 42, tenantB: 7}; !reflect.DeepEqual(db.storage, want) {
		t.Fatalf("storage %v", db.storage)
	}
	if !strings.Contains(log.String(), "measured 1 tenant(s), 1 failed") {
		t.Fatalf("log: %s", log)
	}
}

func TestStorage_Schedule(t *testing.T) {
	daily := &storageMeasurer{hour: 2}
	for now, want := range map[time.Time]time.Duration{
		time.Date(2026, 12, 31, 1, 30, 0, 0, time.UTC): 30 * time.Minute,
		time.Date(2026, 12, 31, 2, 0, 0, 0, time.UTC):  24 * time.Hour,
		time.Date(2026, 12, 31, 23, 0, 0, 0, time.UTC): 3 * time.Hour,
	} {
		if got := daily.untilNext(now); got != want {
			t.Errorf("at %s: %s, want %s", now, got, want)
		}
	}
	if got := (&storageMeasurer{hour: 2, interval: time.Minute}).untilNext(december); got != time.Minute {
		t.Errorf("interval: %s", got)
	}
}

// The S3 client adds up every page and asks only for the given prefix.
func TestS3Store_SizeFollowsPages(t *testing.T) {
	prefix := "tenant_id=" + tenantA + "/"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/fddp-raw-predictions" || q.Get("prefix") != prefix || q.Get("list-type") != "2" {
			t.Errorf("unexpected request %s", r.URL)
		}
		w.Header().Set("Content-Type", "application/xml")
		if q.Get("continuation-token") == "" {
			fmt.Fprint(w, `<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>next</NextContinuationToken>`+
				`<Contents><Key>a</Key><Size>5</Size></Contents><Contents><Key>b</Key><Size>7</Size></Contents></ListBucketResult>`)
			return
		}
		fmt.Fprint(w, `<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>c</Key><Size>30</Size></Contents></ListBucketResult>`)
	}))
	defer srv.Close()
	s := newS3Store(config{S3Endpoint: srv.URL, S3Region: "us-east-1", Bucket: "fddp-raw-predictions",
		AccessKeyID: "k", SecretAccessKey: "s", ForcePathStyle: true, S3Timeout: 5 * time.Second})
	n, err := s.Size(context.Background(), prefix)
	if err != nil || n != 42 {
		t.Fatalf("size %d, err %v", n, err)
	}
}
