# workers/batch-worker/Dockerfile (Task 41, ADR-0034)
#
# Build from the repository root: docker build -f workers/batch-worker/Dockerfile .
FROM python:3.12-slim-bookworm
ENV PYTHONUNBUFFERED=1
# drift-engine first: it is not on PyPI (see this worker's pyproject.toml).
COPY packages/drift-engine /tmp/src/drift-engine
RUN pip install --no-cache-dir /tmp/src/drift-engine
COPY workers/batch-worker /tmp/src/batch-worker
RUN pip install --no-cache-dir /tmp/src/batch-worker && rm -r /tmp/src
USER 65532:65532
# The command chooses the role: worker (nightly batch), backfill-worker, or a
# one-time command such as nightly (README.md).
ENTRYPOINT ["python", "-m", "batch_worker"]
CMD ["worker"]
