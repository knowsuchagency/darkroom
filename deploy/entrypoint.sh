#!/bin/bash
# Runs herdr-core and darkroom side by side. When either one exits the
# container exits, and the stack's restart policy brings both back together.
set -u

mkdir -p "$HOME/.codex" "$HOME/.local/share/darkroom"

if [ ! -s "$HOME/.codex/auth.json" ]; then
  echo "darkroom: no Codex login at $HOME/.codex/auth.json (the host's file is meant to be mounted there)" >&2
  exit 1
fi

hc serve &
hc_pid=$!
for _ in $(seq 1 100); do
  hc server status >/dev/null 2>&1 && break
  sleep 0.2
done

darkroom "$@" &
darkroom_pid=$!

stop() {
  kill -TERM "$darkroom_pid" 2>/dev/null
  hc server stop >/dev/null 2>&1 || kill -TERM "$hc_pid" 2>/dev/null
}
trap stop TERM INT

wait -n "$hc_pid" "$darkroom_pid"
code=$?
stop
wait
exit "$code"
