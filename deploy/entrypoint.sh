#!/bin/sh
set -eu
umask 077
state="$HOME/.gemini/antigravity-cli"
mkdir -p "$state"
login=/run/secrets/darkroom-agy-login
if [ ! -s "$login" ]; then
  echo 'darkroom: missing darkroom-agy-login secret' >&2
  exit 1
fi
# A fresh CLI reads the legacy filename before migrating to unified storage.
# Keep refreshed credentials in the volume; never write back to the host.
for token in "$state/antigravity-oauth-token" "$state/antigravity-oauth-token-unified"; do
  if [ ! -s "$token" ] || [ "$login" -nt "$token" ]; then
    install -m 600 "$login" "$token"
  fi
done
exec darkroom
