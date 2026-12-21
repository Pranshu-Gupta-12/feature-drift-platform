#!/usr/bin/env bash
#
# packages/db-schema/migrate.sh
#
# Applies every *.sql file under migrations/ (in filename order) to the
# target PostgreSQL database, tracking what has already been applied in
# a bookkeeping table so re-running this script is safe. No migration
# framework/dependency manifest is used, consistent with this repo's
# Phase 0 boundary of not adding application dependency manifests before
# they are genuinely needed — this is a ~40-line psql-driven script.
#
# Connection is via the same env vars tools/local-dev-stack uses
# (POSTGRES_USER / POSTGRES_PASSWORD / POSTGRES_DB / POSTGRES_PORT,
# POSTGRES_HOST defaulting to localhost), so this script points at the
# Task 3 local dev Postgres container by default.
#
# Usage:
#   bash packages/db-schema/migrate.sh
#
# Exit code: 0 if every migration applied (or was already applied),
# non-zero on any failure.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
MIGRATIONS_DIR="$SCRIPT_DIR/migrations"

POSTGRES_HOST="${POSTGRES_HOST:-localhost}"
POSTGRES_PORT="${POSTGRES_PORT:-5432}"
POSTGRES_USER="${POSTGRES_USER:-fddp_dev}"
POSTGRES_DB="${POSTGRES_DB:-fddp}"
export PGPASSWORD="${POSTGRES_PASSWORD:-fddp_dev_local_only}"

PSQL="psql -v ON_ERROR_STOP=1 -q -h $POSTGRES_HOST -p $POSTGRES_PORT -U $POSTGRES_USER -d $POSTGRES_DB"

# Bookkeeping table — tooling-internal, not part of the application
# schema itself, so it lives outside the numbered migrations.
$PSQL -c "
CREATE TABLE IF NOT EXISTS schema_migrations (
    version     TEXT PRIMARY KEY,
    applied_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
"

APPLIED_COUNT=0
SKIPPED_COUNT=0

for migration in $(ls "$MIGRATIONS_DIR"/*.sql | sort); do
    version="$(basename "$migration")"
    already_applied="$($PSQL -tAc "SELECT 1 FROM schema_migrations WHERE version = '$version';")"

    if [ "$already_applied" = "1" ]; then
        echo "  [SKIP]  $version (already applied)"
        SKIPPED_COUNT=$((SKIPPED_COUNT + 1))
        continue
    fi

    echo "  [APPLY] $version"
    # One transaction per migration (as timeseries/migrate.sh does): a
    # failure leaves neither a half-applied migration nor its bookkeeping
    # row behind, so a re-run starts that migration again from a clean
    # state. Migrations that carry their own BEGIN/COMMIT (0016 onward)
    # are already atomic; psql only warns about the nested BEGIN.
    $PSQL --single-transaction -f "$migration" \
        -c "INSERT INTO schema_migrations (version) VALUES ('$version');"
    APPLIED_COUNT=$((APPLIED_COUNT + 1))
done

echo ""
echo "Migrations complete: $APPLIED_COUNT applied, $SKIPPED_COUNT already up to date."
