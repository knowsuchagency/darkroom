#!/bin/bash
# Runs `alchemy <args>` in the dev sandbox against the host's isb daemon.
# The API token comes from 1Password for this one command and reaches the
# sandbox only as that command's environment.
set -euo pipefail
cd "$(dirname "$0")/.."

[ -s .image ] || { echo "no .image: run \`mise run image\` first" >&2; exit 1; }
set -a
. ./deploy.env
set +a
# The org the stack lives in. It is handed to Alchemy only: with ISB_ORG in
# this shell's environment the dev sandbox itself would be created in the org.
org=${ISB_ORG:-default}
unset ISB_ORG
export DARKROOM_IMAGE ISB_URL ISB_TOKEN
DARKROOM_IMAGE=$(cat .image)
ISB_URL=http://127.0.0.1:8192
ISB_TOKEN=${ISB_TOKEN:-op://titan/a6a2t5ez6pao5zzwmvbea4tbyu/ISB_TOKEN_DARKROOM}

pass=(-e "ISB_ORG=$org")
for name in DARKROOM_IMAGE ISB_URL ISB_TOKEN ACCESS_TEAM ACCESS_AUD PUBLIC_URL ACCESS_PORT CODEX_AUTH CODEX_MODEL CODEX_EFFORT; do
  pass+=(-e "$name")
done

isb up -d >/dev/null
exec op run -- isb exec darkroom-dev "${pass[@]}" -- bash -lc \
  'cd ~/darkroom && mise use -g bun >/dev/null 2>&1; mise exec bun -- bun install --frozen-lockfile 2>/dev/null || mise exec bun -- bun install; mise exec bun -- bunx alchemy "$@"' alchemy "$@"
