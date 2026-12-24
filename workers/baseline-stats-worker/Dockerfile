# workers/baseline-stats-worker/Dockerfile (Task 41, ADR-0034)
#
# Build from the repository root: docker build -f workers/baseline-stats-worker/Dockerfile .
FROM python:3.12-slim-bookworm
ENV PYTHONUNBUFFERED=1
# drift-engine first: it is not on PyPI (see this worker's pyproject.toml).
COPY packages/drift-engine /tmp/src/drift-engine
RUN pip install --no-cache-dir /tmp/src/drift-engine
COPY workers/baseline-stats-worker /tmp/src/baseline-stats-worker
RUN pip install --no-cache-dir /tmp/src/baseline-stats-worker && rm -r /tmp/src
USER 65532:65532
ENTRYPOINT ["python", "-m", "baseline_stats_worker"]
