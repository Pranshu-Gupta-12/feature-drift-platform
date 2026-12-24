# apps/notification-service/Dockerfile (Task 41, ADR-0034)
#
# Build from the repository root: docker build -f apps/notification-service/Dockerfile .
FROM golang:1.24.7-bookworm AS build
ENV CGO_ENABLED=0 GOTOOLCHAIN=local GOFLAGS=-mod=readonly
WORKDIR /src
COPY packages/auth-middleware packages/auth-middleware
COPY packages/rbac-policy packages/rbac-policy
COPY packages/audit packages/audit
COPY packages/notification-delivery packages/notification-delivery
COPY apps/notification-service apps/notification-service
WORKDIR /src/apps/notification-service
# The build cache is shared by every Go image here; "locked" lets one of them
# compile at a time, so a small computer does not run out of memory.
RUN --mount=type=cache,id=fddp-go-mod,target=/go/pkg/mod \
    --mount=type=cache,id=fddp-go-build,target=/root/.cache/go-build,sharing=locked \
    go build -trimpath -o /out/notification-service .

FROM alpine:3.22
COPY --from=build /out/notification-service /usr/local/bin/notification-service
USER 65532:65532
EXPOSE 8080
CMD ["notification-service"]
