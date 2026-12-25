# workers/platform-health/Dockerfile (Task 42, ADR-0040)
#
# Build from the repository root: docker build -f workers/platform-health/Dockerfile .
FROM golang:1.24.7-bookworm AS build
ENV CGO_ENABLED=0 GOTOOLCHAIN=local GOFLAGS=-mod=readonly
WORKDIR /src
COPY packages/notification-delivery packages/notification-delivery
COPY workers/platform-health workers/platform-health
WORKDIR /src/workers/platform-health
# The build cache is shared by every Go image here; "locked" lets one of them
# compile at a time, so a small computer does not run out of memory.
RUN --mount=type=cache,id=fddp-go-mod,target=/go/pkg/mod \
    --mount=type=cache,id=fddp-go-build,target=/root/.cache/go-build,sharing=locked \
    go build -trimpath -o /out/platform-health .

FROM alpine:3.22
COPY --from=build /out/platform-health /usr/local/bin/platform-health
USER 65532:65532
CMD ["platform-health"]
