# workers/alert-engine/Dockerfile (Task 41, ADR-0034)
#
# Build from the repository root: docker build -f workers/alert-engine/Dockerfile .
FROM golang:1.24.7-bookworm AS build
ENV CGO_ENABLED=0 GOTOOLCHAIN=local GOFLAGS=-mod=readonly
WORKDIR /src
COPY packages/audit packages/audit
COPY workers/alert-engine workers/alert-engine
WORKDIR /src/workers/alert-engine
# The build cache is shared by every Go image here; "locked" lets one of them
# compile at a time, so a small computer does not run out of memory.
RUN --mount=type=cache,id=fddp-go-mod,target=/go/pkg/mod \
    --mount=type=cache,id=fddp-go-build,target=/root/.cache/go-build,sharing=locked \
    go build -trimpath -o /out/alert-engine .

FROM alpine:3.22
COPY --from=build /out/alert-engine /usr/local/bin/alert-engine
USER 65532:65532
CMD ["alert-engine"]
