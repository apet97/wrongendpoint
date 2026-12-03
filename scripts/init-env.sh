#!/usr/bin/env bash
# Writes .env with freshly generated secrets for docker compose.
# Usage: scripts/init-env.sh [base-url]        (default http://localhost:8080)
set -euo pipefail
cd "$(dirname "$0")/.."

if [ -e .env ] && [ "${FORCE:-}" != "1" ]; then
  echo ".env already exists. Keep it: WE_SECRET_KEY decrypts stored secrets." >&2
  echo "Set FORCE=1 to overwrite (this makes stored signing secrets and credentials unreadable)." >&2
  exit 1
fi
command -v openssl >/dev/null || { echo "openssl is required" >&2; exit 1; }

base_url="${1:-http://localhost:8080}"
secret_key="$(openssl rand -base64 32)"
setup_token="$(openssl rand -hex 16)"
db_password="$(openssl rand -hex 20)"

umask 077
cat > .env <<ENV
# WrongEndpoint configuration, generated $(date -u +%Y-%m-%dT%H:%M:%SZ).
# Keep this file private and back it up: WE_SECRET_KEY encrypts stored signing
# secrets and destination credentials. See docs/configuration.md for every option.

WE_BASE_URL=${base_url}
WE_SECRET_KEY=${secret_key}
WE_SETUP_TOKEN=${setup_token}
POSTGRES_PASSWORD=${db_password}

# true: one account, no registration. false: a team with invitations.
WE_SINGLE_USER=true

# strict: destinations must be public internet addresses (use this when other people
#         can create destinations).
# trusted: private and loopback destinations are allowed (your own network, your own users).
WE_OUTBOUND_MODE=strict
ENV

echo "Wrote .env (mode 600)."
echo
echo "  docker compose up -d --build"
echo "  open ${base_url}/setup"
echo
echo "Setup token for the first account: ${setup_token}"
