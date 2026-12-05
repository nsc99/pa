#!/usr/bin/env bash
# Smoke test for the nanobot image: the CLI starts both through the root
# entrypoint (setpriv drop) and as uid 1000 (how lab runs it), and the
# Telegram channel's dependencies are baked in.
set -euo pipefail
image=${1:?image reference required}
docker run --rm "$image" --version
docker run --rm --user 1000:1000 "$image" --version
docker run --rm --user 1000:1000 --entrypoint python "$image" \
  -c 'import telegram, nanobot.channels.telegram.runtime; print("telegram", telegram.__version__)'
echo 'PASS: nanobot CLI runs and the Telegram channel is installed.'
