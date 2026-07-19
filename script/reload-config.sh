#!/usr/bin/env sh
set -eu

# Hot-reload config.yml without restarting the zino-ci process.
# Requires ZINO_DEPLOY_TOKEN in the service environment (same as webhook auth).

if [ -z "${ZINO_DEPLOY_TOKEN:-}" ]; then
  echo "ZINO_DEPLOY_TOKEN is not set" >&2
  exit 1
fi

curl -sf -X POST http://127.0.0.1:8080/api/config/reload \
  -H "Authorization: Bearer ${ZINO_DEPLOY_TOKEN}"

echo
echo "config reload requested"
