# The demo's one-time set-up (Task 41, ADR-0034). LOCAL DEMO ONLY.
# Built from the repository root by docker-compose.demo.yml.
FROM alpine:3.22
RUN apk add --no-cache bash postgresql16-client python3
COPY packages/db-schema /setup/packages/db-schema
COPY tools/local-dev-stack/keycloak/setup_realm.py /setup/
COPY tools/local-dev-stack/demo/setup/databases.sh tools/local-dev-stack/demo/setup/signin.py /setup/
ENV PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1
WORKDIR /setup
