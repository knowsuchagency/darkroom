#!/bin/bash
# Runs herdr's server and darkroom side by side. When either one exits the
# container exits, and the stack's restart policy brings both back together.
set -u

mkdir -p "$HOME/.codex" "$HOME/.config/herdr" "$HOME/.local/share/darkroom"

if [ ! -s "$HOME/.codex/auth.json" ]; then
  echo "darkroom: no Codex login at $HOME/.codex/auth.json (the host's file is meant to be mounted there)" >&2
  exit 1
fi

# herdr's Codex integration: hooks in Codex's home that report each
# conversation's id and state to herdr. Without them a parked session could
# not resume its conversation.
herdr integration install codex >/dev/null || echo "darkroom: could not install herdr's Codex integration" >&2

herdr server &
herdr_pid=$!
for _ in $(seq 1 100); do
  herdr status server >/dev/null 2>&1 && break
  sleep 0.2
done

darkroom "$@" &
darkroom_pid=$!

stop() {
  kill -TERM "$darkroom_pid" 2>/dev/null
  herdr server stop >/dev/null 2>&1 || kill -TERM "$herdr_pid" 2>/dev/null
}
trap stop TERM INT

wait -n "$herdr_pid" "$darkroom_pid"
code=$?
stop
wait
exit "$code"
