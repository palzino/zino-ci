#!/usr/bin/env sh
set -eu

curl -sf -X POST http://127.0.0.1:8080/api/config/reload \
  -H "Authorization: Bearer zino-token"

echo
echo "config reload requested"
