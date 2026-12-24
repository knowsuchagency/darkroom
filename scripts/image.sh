#!/usr/bin/env bash
# `make image`: build darkroom, Antigravity and Codex into isb's registry and note
# the digest in .image.
set -euo pipefail
cd "$(dirname "$0")/.."

tag=$(cat VERSION)
isb --org "${ISB_ORG:-default}" build . --app darkroom --tag "$tag" --dockerfile Dockerfile --arg "VERSION=$tag" | tee /dev/stderr | tail -1 >.image
grep -q '^registry:darkroom:.*@sha256:' .image
