package main

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/feature-drift-platform/workers/archival-worker/gen/eventsv1"
)

// errInvalidEvent marks a Kafka record that cannot be archived: either
// it is not a decodable PredictionEvent, or it lacks the fields the
// archive layout requires (a canonical tenant UUID and occurred_at).
// Such a record is never silently dropped and its offset is never
// committed (approved decision D9) — see consumer.go.
var errInvalidEvent = errors.New("record is not an archivable PredictionEvent")

var tenantIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
var datePattern = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}$`)

// The archive stores timestamps as Parquet TIMESTAMP(NANOS) (int64
// nanoseconds since the Unix epoch), which spans 1677-09-21 to
// 2262-04-11. Anything outside that range cannot be stored losslessly.
var (
	minNanoTime = time.Unix(0, math.MinInt64).UTC()
	maxNanoTime = time.Unix(0, math.MaxInt64).UTC()
)

// decodedEvent is a validated record ready for buffering.
type decodedEvent struct {
	Event    *eventsv1.PredictionEvent
	TenantID string // canonical lowercase UUID, from metadata.tenant_id only
	Date     string // YYYY-MM-DD of metadata.occurred_at, in UTC
}

// decodeEvent decodes a predictions.raw record value. Tenant identity
// comes exclusively from PredictionEvent.metadata.tenant_id — the value
// apps/ingestion-service set from the authenticated Principal — never
// from configuration or Kafka record metadata. The partition date comes
// exclusively from metadata.occurred_at (decision D4), never from the
// archive time.
func decodeEvent(raw []byte) (*decodedEvent, error) {
	var ev eventsv1.PredictionEvent
	if err := proto.Unmarshal(raw, &ev); err != nil {
		return nil, fmt.Errorf("%w: protobuf decode failed: %v", errInvalidEvent, err)
	}
	md := ev.GetMetadata()
	if md == nil {
		return nil, fmt.Errorf("%w: metadata is missing", errInvalidEvent)
	}
	tenant := strings.ToLower(md.GetTenantId())
	if !tenantIDPattern.MatchString(tenant) {
		return nil, fmt.Errorf("%w: metadata.tenant_id is not a canonical UUID", errInvalidEvent)
	}
	occurred, err := archivableTime(md.GetOccurredAt())
	if err != nil {
		return nil, fmt.Errorf("%w: metadata.occurred_at %v", errInvalidEvent, err)
	}
	if gt := ev.GetGroundTruth(); gt != nil && gt.GetObservedAt() != nil {
		if _, err := archivableTime(gt.GetObservedAt()); err != nil {
			return nil, fmt.Errorf("%w: ground_truth.observed_at %v", errInvalidEvent, err)
		}
	}
	return &decodedEvent{Event: &ev, TenantID: tenant, Date: occurred.Format("2006-01-02")}, nil
}

func archivableTime(ts *timestamppb.Timestamp) (time.Time, error) {
	if ts == nil {
		return time.Time{}, errors.New("is missing")
	}
	if err := ts.CheckValid(); err != nil {
		return time.Time{}, errors.New("is not a valid timestamp")
	}
	t := ts.AsTime().UTC()
	if t.Before(minNanoTime) || t.After(maxNanoTime) {
		return time.Time{}, errors.New("is outside the archivable range (1677-09-21..2262-04-11)")
	}
	return t, nil
}

// validatePathComponents re-checks, immediately before building an
// object key, that tenant and date can only produce a
// "tenant_id=<uuid>/date=<YYYY-MM-DD>/" prefix — no '/', '..', absolute
// paths or other characters can reach the key.
func validatePathComponents(tenantID, date string) error {
	if !tenantIDPattern.MatchString(tenantID) {
		return fmt.Errorf("invalid tenant id path component")
	}
	if !datePattern.MatchString(date) {
		return fmt.Errorf("invalid date path component")
	}
	if _, err := time.Parse("2006-01-02", date); err != nil {
		return fmt.Errorf("invalid date path component")
	}
	return nil
}
