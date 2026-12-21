#!/usr/bin/env bash
#
# workers/alert-engine/gen/generate.sh
#
# Regenerates this worker's own Go bindings for the contracts it consumes
# and produces (events/v1/common.proto, drift_metrics_computed_event.proto,
# alert_triggered_event.proto) from packages/schema-contracts, the single
# source of truth (EDD §25). Same approach as workers/stream-worker and
# apps/audit-service: the .proto files are NOT modified; their
# repo-relative `go_package` placeholder is mapped to this module's import
# path with M-flags at generation time. The worker keeps its own copy so
# it never imports code from another app or worker module (ADR-0002).
#
# Requirements: protoc (>= 3.12) and protoc-gen-go v1.34.2 (matching the
# google.golang.org/protobuf runtime version in ../go.mod).
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$HERE/../../.." && pwd)"
CONTRACTS="$REPO_ROOT/packages/schema-contracts"
GO_PKG="github.com/feature-drift-platform/workers/alert-engine/gen/eventsv1"

protoc \
  --proto_path="$CONTRACTS" \
  --go_out="$HERE/eventsv1" \
  --go_opt=paths=source_relative \
  --go_opt=Mevents/v1/common.proto="$GO_PKG" \
  --go_opt=Mevents/v1/drift_metrics_computed_event.proto="$GO_PKG" \
  --go_opt=Mevents/v1/alert_triggered_event.proto="$GO_PKG" \
  events/v1/common.proto events/v1/drift_metrics_computed_event.proto events/v1/alert_triggered_event.proto

mv "$HERE"/eventsv1/events/v1/*.pb.go "$HERE/eventsv1/"
rm -rf "$HERE/eventsv1/events"
