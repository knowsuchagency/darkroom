#!/usr/bin/env bash
# Run a command in the dev sandbox (isb.yaml): `scripts/sandbox.sh 'go test ./...'`.
# A claude.ai cloud session is already an isolated machine with no isb: there the
# command runs directly.
set -euo pipefail
cd "$(dirname "$0")/.."

if [ "${CLAUDE_CODE_REMOTE:-}" = true ]; then
  source scripts/toolchain.sh
  exec bash -c "$*"
fi
# never in an org: ISB_ORG names the org a deploy goes to
unset ISB_ORG
# `up -d` reconciles: it creates the sandbox once and is a no-op while it runs
isb up -d >/dev/null 2>&1 || isb up -d
exec isb exec darkroom-dev -- bash -lc "cd ~/darkroom && . scripts/toolchain.sh && $*"
