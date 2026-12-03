#!/usr/bin/env bash
# Starts a WrongEndpoint server with an empty database for the end-to-end tests.
set -euo pipefail
cd "$(dirname "$0")/../.."
ADMIN_URL="${WE_TEST_DATABASE_URL:-postgres://wrongendpoint:devpassword@127.0.0.1:55440/wrongendpoint?sslmode=disable}"
DB="we_e2e"
if command -v psql >/dev/null 2>&1; then
  psql "$ADMIN_URL" -q -c "DROP DATABASE IF EXISTS $DB WITH (FORCE)" -c "CREATE DATABASE $DB"
else
  docker exec wrongendpoint-dev-pg psql -U wrongendpoint -d postgres -q -c "DROP DATABASE IF EXISTS $DB WITH (FORCE)" -c "CREATE DATABASE $DB"
fi
export WE_DATABASE_URL="${ADMIN_URL%/*}/$DB?sslmode=disable"
export WE_LISTEN_ADDR="127.0.0.1:${WE_E2E_PORT:-8492}"
export WE_BASE_URL="http://localhost:${WE_E2E_PORT:-8492}"
export WE_SECRET_KEY="ZTJlLW9ubHkta2V5LWRvLW5vdC11c2UtaW4tcHJvZCE="
export WE_SETUP_TOKEN="e2e-setup-token"
export WE_OUTBOUND_MODE="trusted"
export WE_REGISTRATION="invite"
export WE_LOG_LEVEL="warn"
export WE_WORKER_POLL_INTERVAL_MS="200"
exec ./bin/wrongendpoint-server serve
