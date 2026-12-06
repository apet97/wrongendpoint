#!/usr/bin/env bash
set +x
set -euo pipefail
cd "$(dirname "$0")/.."

if [ -d .env ]; then
  echo ".env is a directory. Choose a configuration file." >&2
  exit 1
fi
if { [ -e .env ] || [ -L .env ]; } && [ "${FORCE:-}" != "1" ]; then
  echo ".env already exists. Keep it: WE_SECRET_KEY decrypts stored secrets." >&2
  echo "Set FORCE=1 to overwrite (this makes stored signing secrets and credentials unreadable)." >&2
  exit 1
fi
command -v openssl >/dev/null || { echo "openssl is required" >&2; exit 1; }

base_url="${1:-http://localhost:8080}"
secret_key="$(openssl rand -base64 32)"
setup_token="$(openssl rand -hex 16)"
db_password="$(openssl rand -hex 20)"

if [ -z "$secret_key" ] || [ -z "$setup_token" ] || [ -z "$db_password" ]; then
  echo "Credential generation failed." >&2
  exit 1
fi

umask 077
tmp_env="$(mktemp .env.XXXXXXXX)"
trap 'rm -f "$tmp_env"' EXIT
cat > "$tmp_env" <<ENV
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

if [ "${FORCE:-}" = "1" ]; then
  mv -f "$tmp_env" .env
else
  ln "$tmp_env" .env
fi

echo "Wrote .env (mode 600)."
echo
echo "  docker compose up -d --build"
echo "  open /setup at the configured base URL"
echo
echo "Enter WE_SETUP_TOKEN from the private .env file to create the first account."
