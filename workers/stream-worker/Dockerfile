# workers/stream-worker/Dockerfile (Task 41, ADR-0034)
#
# Build from the repository root: docker build -f workers/stream-worker/Dockerfile .
FROM golang:1.24.7-bookworm AS build
ENV CGO_ENABLED=0 GOTOOLCHAIN=local GOFLAGS=-mod=readonly
WORKDIR /src
COPY workers/stream-worker workers/stream-worker
WORKDIR /src/workers/stream-worker
# The build cache is shared by every Go image here; "locked" lets one of them
# compile at a time, so a small computer does not run out of memory.
RUN --mount=type=cache,id=fddp-go-mod,target=/go/pkg/mod \
    --mount=type=cache,id=fddp-go-build,target=/root/.cache/go-build,sharing=locked \
    go build -trimpath -o /out/stream-worker .

# The worker computes drift in packages/drift-engine, through its Python bridge
# (ADR-0003): the one Go program that needs Python beside it.
FROM python:3.12-slim-bookworm
COPY packages/drift-engine /tmp/drift-engine
RUN pip install --no-cache-dir /tmp/drift-engine && rm -r /tmp/drift-engine
COPY --from=build /out/stream-worker /usr/local/bin/stream-worker
COPY workers/stream-worker/bridge/drift_bridge.py /opt/bridge/drift_bridge.py
ENV BRIDGE_PYTHON=python3 BRIDGE_SCRIPT=/opt/bridge/drift_bridge.py PYTHONDONTWRITEBYTECODE=1
USER 65532:65532
CMD ["stream-worker"]
