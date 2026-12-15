#!/bin/bash
# Runs `alchemy <args>` in the dev sandbox against the isb daemon, through its
# public hostname. The daemon sits behind Cloudflare Access, so a deploy needs
# two credentials: an Access service token to get past Access, and an isb API
# token that says what it may do. Both come from 1Password for this one
# command and reach the sandbox only as that command's environment.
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
# Seed once, on deploy only. Never pass the host login to the build sandbox.
if [[ $1 == deploy ]] && ! isb --org "$org" secret inspect darkroom-agy-login >/dev/null 2>&1; then
  isb --org "$org" secret create darkroom-agy-login "$AGY_AUTH"
fi
vault=op://titan/a6a2t5ez6pao5zzwmvbea4tbyu
export DARKROOM_IMAGE ISB_URL ISB_TOKEN CF_ACCESS_CLIENT_ID CF_ACCESS_CLIENT_SECRET
DARKROOM_IMAGE=$(cat .image)
ISB_URL=${ISB_URL:-https://isb.orangecountyai.com}
ISB_TOKEN=${ISB_TOKEN:-$vault/ISB_TOKEN_DARKROOM}
CF_ACCESS_CLIENT_ID=${CF_ACCESS_CLIENT_ID:-$vault/DARKROOM_CF_ACCESS_CLIENT_ID}
CF_ACCESS_CLIENT_SECRET=${CF_ACCESS_CLIENT_SECRET:-$vault/DARKROOM_CF_ACCESS_CLIENT_SECRET}

pass=(-e "ISB_ORG=$org")
for name in DARKROOM_IMAGE ISB_URL ISB_TOKEN CF_ACCESS_CLIENT_ID CF_ACCESS_CLIENT_SECRET \
  ACCESS_TEAM ACCESS_AUD PUBLIC_URL ACCESS_PORT AGY_MODEL AGY_EFFORT \
  ENGINE CODEX_AUTH CODEX_MODEL CODEX_EFFORT; do
  pass+=(-e "$name")
done

isb up -d >/dev/null
exec op run -- isb exec darkroom-dev "${pass[@]}" -- bash -lc \
  'cd ~/darkroom && mise use -g bun >/dev/null 2>&1; mise exec bun -- bun install --frozen-lockfile 2>/dev/null || mise exec bun -- bun install; mise exec bun -- bunx alchemy "$@"' alchemy "$@"
