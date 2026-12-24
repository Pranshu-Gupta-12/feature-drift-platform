#!/usr/bin/env bash
#
# tools/local-dev-stack/demo/seeder/gen/generate.sh
#
# Regenerates the Go bindings of the one Protobuf contract the demo's
# seeder writes (events/v1/prediction_event.proto, and the common.proto it
# imports) from packages/schema-contracts. Same approach as
# workers/stream-worker/gen/generate.sh: the .proto files are NOT modified,
# their `go_package` placeholder is mapped to this module's import path
# with M-flags, and the seeder keeps its own copy so it never imports code
# from an app or worker module (EDD §25 module boundaries).
#
# Requirements: protoc (>= 3.12) and protoc-gen-go v1.34.2 (matching
# the google.golang.org/protobuf runtime version in ../go.mod).
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$HERE/../../../../.." && pwd)"
CONTRACTS="$REPO_ROOT/packages/schema-contracts"
GO_PKG="github.com/feature-drift-platform/tools/local-dev-stack/demo/seeder/gen/eventsv1"

protoc \
  --proto_path="$CONTRACTS" \
  --go_out="$HERE/eventsv1" \
  --go_opt=paths=source_relative \
  --go_opt=Mevents/v1/common.proto="$GO_PKG" \
  --go_opt=Mevents/v1/prediction_event.proto="$GO_PKG" \
  events/v1/common.proto events/v1/prediction_event.proto

mv "$HERE"/eventsv1/events/v1/*.pb.go "$HERE/eventsv1/"
rm -rf "$HERE/eventsv1/events"
