#!/usr/bin/env bash
# `make setup`: the pinned go and bun, then the dependencies, in the dev sandbox.
# A claude.ai cloud session runs this as it starts (.claude/settings.json).
set -euo pipefail
cd "$(dirname "$0")/.."
scripts/sandbox.sh 'go mod download && bun install --no-save'

# keep the pinned go and bun on PATH for the rest of the cloud session
if [ "${CLAUDE_CODE_REMOTE:-}" = true ] && [ -n "${CLAUDE_ENV_FILE:-}" ]; then
  source scripts/toolchain.sh
  echo "export PATH=\"$(go env GOROOT)/bin:$bun_dir/bin:\$PATH\"" >>"$CLAUDE_ENV_FILE"
fi
