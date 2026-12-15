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
# Codex's login is the host's auth.json, mounted as one file. Without it the
# codex engine fails its jobs; Antigravity still works.
mkdir -p "$HOME/.codex"
if [ ! -s "$HOME/.codex/auth.json" ]; then
  echo 'darkroom: no Codex login at ~/.codex/auth.json; the codex engine will fail' >&2
fi
exec darkroom
