#!/usr/bin/env bash
set +x
set -euo pipefail
cd "$(dirname "$0")/../.."
: "${WE_TEST_DATABASE_URL:?supply the allocated fixture database URL}"
: "${WE_FIXTURE_OUTPUT_DIR:?supply the allocated output directory}"
: "${WE_E2E_PORT:?supply the allocated E2E port}"
[[ "$WE_E2E_PORT" =~ ^[1-9][0-9]{0,4}$ ]] && (( WE_E2E_PORT <= 65535 )) || exit 1
# No administrative connection or Docker fallback. The database is provisioned
# and marked by the caller, and the application requires a fresh public schema.
export WE_DATABASE_URL="$WE_TEST_DATABASE_URL"
export WE_LISTEN_ADDR="127.0.0.1:$WE_E2E_PORT"
export WE_BASE_URL="http://127.0.0.1:$WE_E2E_PORT"
export WE_INGEST_BASE_URL="$WE_BASE_URL"
if [[ "${WE_E2E_SEPARATE_INGEST:-0}" == 1 ]]; then
  export WE_INGEST_BASE_URL="http://localhost:$WE_E2E_PORT"
fi
export WE_ROLE=all
export WE_SECRET_KEY="ZTJlLW9ubHkta2V5LWRvLW5vdC11c2UtaW4tcHJvZCE="
export WE_SETUP_TOKEN="${WE_SETUP_TOKEN:?supply the fixture bootstrap credential}"
export WE_OUTBOUND_MODE="strict"
export WE_OUTBOUND_ALLOW_CIDRS="127.0.0.0/8,::1/128"
export WE_OUTBOUND_ALLOW_HOSTS="127.0.0.1,localhost"
export WE_OUTBOUND_ALLOW_PORTS="$WE_E2E_PORT"
export WE_DESTINATION_VERIFICATION="off"
export WE_SELF_RETURN_ORIGINS="$WE_BASE_URL"
export WE_REGISTRATION="invite"
export WE_LOG_LEVEL="warn"
export WE_WORKER_POLL_INTERVAL_MS="200"
exec go run ./e2e/cmd/withissuer
