#!/usr/bin/env bash
#
# tools/local-dev-stack/demo/setup/databases.sh (Task 41, ADR-0034)
#
# LOCAL DEMO ONLY. The demo's keys and databases, before any service starts:
#   1. random signing keys, made once per installation and kept in a volume;
#   2. both databases' migrations, with the repository's own runners;
#   3. a local-only password for every service's own login;
#   4. the key that checks the gateway's signed tenants, in both databases.
# Safe to run again: each step leaves alone what is already there.
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
KEYS="${KEYS_DIR:-/run/fddp-demo}"
SERVICE_UID=65532 # the user every service image runs as

umask 077
random_key() { head -c 32 /dev/urandom | base64 | tr -d '\n'; }

if [ ! -s "$KEYS/all" ]; then
  {
    echo "SESSION=$(random_key)"
    echo "ASSERTION=$(random_key)"
    echo "ACCOUNTS=$(random_key)"
    echo "NOTIFICATION=$(random_key)"
    echo "API_KEY=fddp_demo_$(random_key | tr -d '+/=')"
  } > "$KEYS/all.new"
  mv "$KEYS/all.new" "$KEYS/all"
fi
# An installation made before Task 42 has no HEALTH key yet.
grep -q '^HEALTH=' "$KEYS/all" || echo "HEALTH=$(random_key)" >> "$KEYS/all"
# shellcheck disable=SC1091
. "$KEYS/all"

# One file per reader, with only what that service needs.
give() { # give <file>: its content comes from standard input
  cat > "$KEYS/$1.new"
  chown "$SERVICE_UID:$SERVICE_UID" "$KEYS/$1.new"
  chmod 0400 "$KEYS/$1.new"
  mv -f "$KEYS/$1.new" "$KEYS/$1"
}
give gateway.env <<EOF
export SESSION_KEYS='demo:$SESSION'
export ASSERTION_KEYS='demo:$ASSERTION'
export ACCOUNTS_TOKEN='$ACCOUNTS'
export HEALTH_TOKEN='$HEALTH'
EOF
give accounts.env <<EOF
export INTERNAL_TOKEN='$ACCOUNTS'
EOF
give health.env <<EOF
export INTERNAL_TOKEN='$HEALTH'
EOF
give notifications.env <<EOF
export NOTIFICATION_SECRET_KEYS='demo:$NOTIFICATION'
export NOTIFICATION_SECRET_ACTIVE_KEY_ID='demo'
EOF
give api-key <<EOF
$API_KEY
EOF
chmod 0755 "$KEYS"

quietly() { # a migration runner's list is shown only when it fails
  local out
  out="$("$@" 2>&1)" || { echo "$out"; return 1; }
  echo "$out" | tail -n 1
}
echo "Setting up the databases ..."
quietly bash "$HERE/packages/db-schema/migrate.sh"
quietly bash "$HERE/packages/db-schema/timeseries/migrate.sh"

finish() { # finish <host> <port> <database>: passwords, then the key
  psql -X -q -v ON_ERROR_STOP=1 -h "$1" -p "$2" -U "$POSTGRES_USER" -d "$3" <<EOF
SELECT format('ALTER ROLE %I PASSWORD %L', rolname, rolname || '_local_only')
  FROM pg_roles WHERE rolname LIKE 'fddp\\_%' AND rolcanlogin AND NOT rolsuper \gexec
\o /dev/null
SELECT fddp_auth.put_key('demo', decode('$ASSERTION', 'base64'), now() - interval '1 hour', NULL);
EOF
}
export PGPASSWORD="$POSTGRES_PASSWORD"
finish "$POSTGRES_HOST" "$POSTGRES_PORT" "$POSTGRES_DB"
finish "$TIMESCALE_HOST" "$TIMESCALE_PORT" "$TIMESCALE_DB"
echo "The databases are ready."
