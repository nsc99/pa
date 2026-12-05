#!/usr/bin/env bash
set -euo pipefail
image=${1:?image reference required}
docker run --rm "$image" --version
docker run --rm --user 1000:1000 "$image" --version
docker run --rm --user 1000:1000 --entrypoint python "$image" \
  -c 'import telegram, nanobot.channels.telegram.runtime; print("telegram", telegram.__version__)'
echo 'PASS: nanobot CLI runs and the Telegram channel is installed.'
