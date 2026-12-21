#!/usr/bin/env bash
#
# apps/audit-service/gen/generate.sh
#
# Regenerates this service's own Go bindings for the AuditEvent contract
# (events/v1/common.proto + events/v1/audit_event.proto) from
# packages/schema-contracts, the single source of truth (EDD §25). Same
# approach as workers/archival-worker/gen/generate.sh: the .proto files
# are NOT modified; their repo-relative `go_package` placeholder is mapped
# to this module's import path with M-flags at generation time. The
# service keeps its own copy (ADR-0002); it is the only component that
# publishes or consumes audit.events (ADR-0006).
#
# Requirements: protoc (>= 3.12) and protoc-gen-go v1.34.2 (matching the
# google.golang.org/protobuf runtime version in ../go.mod).
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$HERE/../../.." && pwd)"
CONTRACTS="$REPO_ROOT/packages/schema-contracts"
GO_PKG="github.com/feature-drift-platform/apps/audit-service/gen/eventsv1"

protoc \
  --proto_path="$CONTRACTS" \
  --go_out="$HERE/eventsv1" \
  --go_opt=paths=source_relative \
  --go_opt=Mevents/v1/common.proto="$GO_PKG" \
  --go_opt=Mevents/v1/audit_event.proto="$GO_PKG" \
  events/v1/common.proto events/v1/audit_event.proto

mv "$HERE"/eventsv1/events/v1/*.pb.go "$HERE/eventsv1/"
rm -rf "$HERE/eventsv1/events"
