# workers/notification-dispatch-worker/Dockerfile (Task 41, ADR-0034)
#
# Build from the repository root: docker build -f workers/notification-dispatch-worker/Dockerfile .
FROM golang:1.24.7-bookworm AS build
ENV CGO_ENABLED=0 GOTOOLCHAIN=local GOFLAGS=-mod=readonly
WORKDIR /src
COPY packages/notification-delivery packages/notification-delivery
COPY workers/notification-dispatch-worker workers/notification-dispatch-worker
WORKDIR /src/workers/notification-dispatch-worker
# The build cache is shared by every Go image here; "locked" lets one of them
# compile at a time, so a small computer does not run out of memory.
RUN --mount=type=cache,id=fddp-go-mod,target=/go/pkg/mod \
    --mount=type=cache,id=fddp-go-build,target=/root/.cache/go-build,sharing=locked \
    go build -trimpath -o /out/notification-dispatch-worker .

FROM alpine:3.22
COPY --from=build /out/notification-dispatch-worker /usr/local/bin/notification-dispatch-worker
USER 65532:65532
CMD ["notification-dispatch-worker"]
