# apps/billing-service/Dockerfile (Task 41, ADR-0034)
#
# Build from the repository root: docker build -f apps/billing-service/Dockerfile .
FROM golang:1.24.7-bookworm AS build
ENV CGO_ENABLED=0 GOTOOLCHAIN=local GOFLAGS=-mod=readonly
WORKDIR /src
COPY packages/auth-middleware packages/auth-middleware
COPY packages/rbac-policy packages/rbac-policy
COPY apps/billing-service apps/billing-service
WORKDIR /src/apps/billing-service
# The build cache is shared by every Go image here; "locked" lets one of them
# compile at a time, so a small computer does not run out of memory.
RUN --mount=type=cache,id=fddp-go-mod,target=/go/pkg/mod \
    --mount=type=cache,id=fddp-go-build,target=/root/.cache/go-build,sharing=locked \
    go build -trimpath -o /out/billing-service .

FROM alpine:3.22
COPY --from=build /out/billing-service /usr/local/bin/billing-service
USER 65532:65532
EXPOSE 8080
CMD ["billing-service"]
