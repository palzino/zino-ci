#!/usr/bin/env sh
set -eu

# Self-deploy for zino-ci on obs-a (OpenRC).
# Swaps the built binary (temp -> main) and schedules a deferred service restart
# so the in-flight deployment job can finish before the process exits.

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

if [ ! -f temp ]; then
  echo "temp binary missing; run build_steps first" >&2
  exit 1
fi

if [ -f main ]; then
  mv main main.backup
fi
mv temp main
chmod +x main

nohup sh -c 'sleep 2 && rc-service zino-ci restart' >/tmp/zino-ci-restart.log 2>&1 &
echo "scheduled zino-ci restart"
