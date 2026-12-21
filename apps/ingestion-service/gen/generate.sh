#!/usr/bin/env bash
#
# apps/ingestion-service/gen/generate.sh
#
# Regenerates the Go bindings for the two Protobuf contracts the
# ingestion service produces (events/v1/common.proto and
# events/v1/prediction_event.proto) from packages/schema-contracts —
# the single source of truth (EDD §25). The .proto files are NOT
# modified: their `go_package` option is a repo-relative placeholder
# rather than a Go module path, so the M-flags below map each file to
# this module's import path at generation time instead.
#
# Requirements: protoc (>= 3.12) and protoc-gen-go v1.34.2 (matching
# the google.golang.org/protobuf runtime version in ../go.mod).
#
# Usage (from anywhere): bash apps/ingestion-service/gen/generate.sh
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$HERE/../../.." && pwd)"
CONTRACTS="$REPO_ROOT/packages/schema-contracts"
GO_PKG="github.com/feature-drift-platform/apps/ingestion-service/gen/eventsv1"

protoc \
  --proto_path="$CONTRACTS" \
  --go_out="$HERE/eventsv1" \
  --go_opt=paths=source_relative \
  --go_opt=Mevents/v1/common.proto="$GO_PKG" \
  --go_opt=Mevents/v1/prediction_event.proto="$GO_PKG" \
  --go_opt=Mevents/v1/ground_truth_event.proto="$GO_PKG" \
  events/v1/common.proto events/v1/prediction_event.proto \
  events/v1/ground_truth_event.proto

# paths=source_relative writes into eventsv1/events/v1/; flatten so the
# package directory matches its import path.
mv "$HERE"/eventsv1/events/v1/*.pb.go "$HERE/eventsv1/"
rm -rf "$HERE/eventsv1/events"
