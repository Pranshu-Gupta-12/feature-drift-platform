#!/usr/bin/env bash
#
# packages/db-schema/timeseries/migrate.sh
#
# Applies every *.sql file in this directory (in filename order) to the
# TimescaleDB metrics database, tracking applied versions in that
# database's own schema_migrations table, so re-running is safe. Same
# shape as ../migrate.sh (the OLTP runner), but a separate database and a
# separate migration sequence: it never touches ../migrations/.
#
# Connection uses the TimescaleDB variables from tools/local-dev-stack
# (TIMESCALE_USER / TIMESCALE_PASSWORD / TIMESCALE_DB / TIMESCALE_PORT,
# TIMESCALE_HOST defaulting to localhost). Run it as the database owner
# (fddp_dev locally), never as the fddp_metrics_app runtime role.
#
# 0002 requires the TimescaleDB extension; against plain PostgreSQL the
# runner applies 0001 and then fails at 0002 with a non-zero exit code.
#
# Usage:
#   bash packages/db-schema/timeseries/migrate.sh
#
# Exit code: 0 if every migration applied (or was already applied),
# non-zero on any failure.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

TIMESCALE_HOST="${TIMESCALE_HOST:-localhost}"
TIMESCALE_PORT="${TIMESCALE_PORT:-5433}"
TIMESCALE_USER="${TIMESCALE_USER:-fddp_dev}"
TIMESCALE_DB="${TIMESCALE_DB:-fddp_metrics}"
export PGPASSWORD="${TIMESCALE_PASSWORD:-fddp_dev_local_only}"

PSQL="psql -v ON_ERROR_STOP=1 -q -h $TIMESCALE_HOST -p $TIMESCALE_PORT -U $TIMESCALE_USER -d $TIMESCALE_DB"

$PSQL -c "
CREATE TABLE IF NOT EXISTS schema_migrations (
    version     TEXT PRIMARY KEY,
    applied_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
"

APPLIED_COUNT=0
SKIPPED_COUNT=0

for migration in $(ls "$SCRIPT_DIR"/*.sql | sort); do
    version="$(basename "$migration")"
    already_applied="$($PSQL -tAc "SELECT 1 FROM schema_migrations WHERE version = '$version';")"
    if [ "$already_applied" = "1" ]; then
        echo "  [SKIP]  $version (already applied)"
        SKIPPED_COUNT=$((SKIPPED_COUNT + 1))
        continue
    fi
    echo "  [APPLY] $version"
    # One transaction per migration: a failure leaves neither the
    # migration's changes nor its bookkeeping row behind.
    $PSQL --single-transaction -f "$migration" \
        -c "INSERT INTO schema_migrations (version) VALUES ('$version');"
    APPLIED_COUNT=$((APPLIED_COUNT + 1))
done

echo ""
echo "Timeseries migrations complete: $APPLIED_COUNT applied, $SKIPPED_COUNT already up to date."
