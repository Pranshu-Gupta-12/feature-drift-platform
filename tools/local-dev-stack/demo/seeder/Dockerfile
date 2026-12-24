# The demo's sample-data seeder (Task 41, ADR-0034). LOCAL DEMO ONLY.
# Built from the repository root by docker-compose.demo.yml.
FROM golang:1.24.7-bookworm AS build
ENV CGO_ENABLED=0 GOTOOLCHAIN=local GOFLAGS=-mod=readonly
WORKDIR /src
COPY tools/local-dev-stack/demo/seeder ./
# The caches are shared by every Go image of the repository; "locked" lets one
# of them compile at a time, so a small computer does not run out of memory.
RUN --mount=type=cache,id=fddp-go-mod,target=/go/pkg/mod,sharing=locked \
    --mount=type=cache,id=fddp-go-build,target=/root/.cache/go-build,sharing=locked \
    go build -trimpath -o /out/seeder .

FROM alpine:3.22
COPY --from=build /out/seeder /usr/local/bin/seeder
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/seeder"]
