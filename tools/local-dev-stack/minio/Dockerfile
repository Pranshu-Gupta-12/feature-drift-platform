# tools/local-dev-stack/minio/Dockerfile
#
# MinIO for the local dev stack, built from MinIO's official source at the
# release this stack has always pinned. Since 2026 the published images
# (Docker Hub minio/minio: repository removed; quay.io/minio/minio: gated) and
# the release binaries (dl.min.io: "410 Gone") are no longer distributed; the
# open-source MinIO projects are archived and unmaintained. LOCAL AND TEST USE
# ONLY: this build receives no security updates. License: AGPL-3.0 (copied
# into the image).
#
#   source  https://github.com/minio/minio
#   tag     RELEASE.2024-07-16T23-46-41Z
#   commit  3535197f993dea840dcb96302ba4d883dc619097 (checked after fetch)
#   build   as upstream `make build`: CGO_ENABLED=0 go build -tags kqueue
#           -trimpath, ldflags from buildscripts/gen-ldflags.go with
#           MINIO_RELEASE=RELEASE, so `minio --version` reports the release.
#
# `docker compose up` builds it on first use (see docker-compose.yml).
FROM golang:1.22.12-bookworm AS build
ARG MINIO_COMMIT=3535197f993dea840dcb96302ba4d883dc619097
ARG MINIO_RELEASE_TIME=2024-07-16T23:46:41Z
ENV CGO_ENABLED=0 GOTOOLCHAIN=local GOFLAGS=-mod=readonly
WORKDIR /src
RUN git init -q . \
 && git remote add origin https://github.com/minio/minio.git \
 && git fetch -q --depth 1 origin "$MINIO_COMMIT" \
 && git checkout -q FETCH_HEAD \
 && test "$(git rev-parse HEAD)" = "$MINIO_COMMIT"
RUN LDFLAGS="$(MINIO_RELEASE=RELEASE go run buildscripts/gen-ldflags.go "$MINIO_RELEASE_TIME")" \
 && go build -tags kqueue -trimpath -ldflags "$LDFLAGS" -o /out/minio \
 && /out/minio --version

FROM debian:bookworm-slim
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl \
 && rm -rf /var/lib/apt/lists/*
COPY --from=build /out/minio /usr/bin/minio
COPY --from=build /src/LICENSE /usr/share/doc/minio/LICENSE
EXPOSE 9000 9001
VOLUME ["/data"]
ENTRYPOINT ["/usr/bin/minio"]
