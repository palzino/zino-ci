#!/usr/bin/env sh
set -eu

# Ask the running zino-ci to reload config.yml (target zino-ci-config).
#
# The deploy job runs this over SSH as a login shell, which does not inherit the
# service environment. The token is therefore taken from ZINO_DEPLOY_TOKEN when
# exported, otherwise from the OpenRC service env file that the service itself
# is started with (/etc/conf.d/zino-ci, root-owned 0600). The file is sourced in
# a subshell so nothing else from it leaks into this script.
#
# Overrides: ZINO_CI_ENV_FILE (env file path), ZINO_CI_URL (base URL).

ENV_FILE="${ZINO_CI_ENV_FILE:-/etc/conf.d/zino-ci}"
BASE_URL="${ZINO_CI_URL:-http://127.0.0.1:8080}"

token="${ZINO_DEPLOY_TOKEN:-}"
if [ -z "$token" ] && [ -r "$ENV_FILE" ]; then
  token="$(set +eu; . "$ENV_FILE" >/dev/null 2>&1; printf '%s' "${ZINO_DEPLOY_TOKEN:-}")" || token=""
fi

if [ -z "$token" ]; then
  echo "reload-config: ZINO_DEPLOY_TOKEN is not set: export it, or define it in $ENV_FILE (the zino-ci service env file)" >&2
  exit 2
fi

# The header is read from stdin so the token never appears in a process listing.
printf 'Authorization: Bearer %s\n' "$token" |
  curl --fail-with-body -sS -X POST "$BASE_URL/api/config/reload" -H @-

echo
echo "config reload requested"
