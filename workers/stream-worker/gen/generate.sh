#!/usr/bin/env bash
#
# workers/stream-worker/gen/generate.sh
#
# Regenerates this worker's own Go bindings for the PredictionEvent
# contract it consumes (events/v1/common.proto + prediction_event.proto)
# and the DriftMetricsComputedEvent contract it publishes (Task 19,
# drift_metrics_computed_event.proto) from packages/schema-contracts, the
# single source of truth (EDD §25).
# Same approach as apps/ingestion-service/gen/generate.sh and
# workers/archival-worker/gen/generate.sh: the .proto files are NOT
# modified — their repo-relative `go_package` placeholder is mapped to
# this module's import path with M-flags at generation time. The worker
# keeps its own copy so it never imports code from another app or worker
# module (EDD §25 module boundaries).
#
# Requirements: protoc (>= 3.12) and protoc-gen-go v1.34.2 (matching
# the google.golang.org/protobuf runtime version in ../go.mod).
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$HERE/../../.." && pwd)"
CONTRACTS="$REPO_ROOT/packages/schema-contracts"
GO_PKG="github.com/feature-drift-platform/workers/stream-worker/gen/eventsv1"

protoc \
  --proto_path="$CONTRACTS" \
  --go_out="$HERE/eventsv1" \
  --go_opt=paths=source_relative \
  --go_opt=Mevents/v1/common.proto="$GO_PKG" \
  --go_opt=Mevents/v1/prediction_event.proto="$GO_PKG" \
  --go_opt=Mevents/v1/drift_metrics_computed_event.proto="$GO_PKG" \
  events/v1/common.proto events/v1/prediction_event.proto events/v1/drift_metrics_computed_event.proto

mv "$HERE"/eventsv1/events/v1/*.pb.go "$HERE/eventsv1/"
rm -rf "$HERE/eventsv1/events"
