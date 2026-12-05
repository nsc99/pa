#!/usr/bin/env bash
# Smoke test of the assistant-tools image on a Linux host with Docker.
# Usage: bash scripts/test-container.sh IMAGE_ARCHIVE   (from `nix build .#container`)
#
# Starts a throwaway Postgres on 127.0.0.1 and the image with synthetic
# configuration, read-only root filesystem and no capabilities. Telegram's
# host name points at 127.0.0.1, so no request leaves the machine.
set -euo pipefail
image=${1:?image archive required}
if ! command -v initdb >/dev/null; then
  # Postgres comes from the flake's dev shell.
  exec nix develop "$(dirname "$0")/.." --command bash "$0" "$@"
fi

pg_port=55432
mcp_port=18080
metrics_port=19090
workspace=$(mktemp -d /tmp/assistant-tools-smoke.XXXXXX)
container_id=
cleanup() {
  if [ -n "$container_id" ]; then
    docker logs "$container_id" || true
    docker rm -f "$container_id" >/dev/null || true
  fi
  pg_ctl -D "$workspace/pg" -m immediate -w stop >/dev/null 2>&1 || true
  rm -rf "$workspace"
}
trap cleanup EXIT

unset PGHOST PGPORT PGDATABASE PGUSER PGPASSWORD PGSERVICE PGSERVICEFILE PGOPTIONS
initdb -D "$workspace/pg" --auth=trust --username=assistant --locale=C --encoding=UTF8 >/dev/null
pg_ctl -D "$workspace/pg" -l "$workspace/pg.log" -w \
  -o "-F -k $workspace -c listen_addresses=127.0.0.1 -p $pg_port" start >/dev/null
createdb -h 127.0.0.1 -p "$pg_port" -U assistant assistant

loaded=$(docker load --input "$image" | sed -n 's/^Loaded image: //p')
[ -n "$loaded" ] || { echo "no tagged image in $image" >&2; exit 1; }
container_id=$(docker run -d --network host --read-only --cap-drop ALL --security-opt no-new-privileges \
  --add-host api.telegram.org:127.0.0.1 \
  -e DATABASE_URL="postgres://assistant@127.0.0.1:$pg_port/assistant?sslmode=disable" \
  -e TELEGRAM_TOKEN=000000:smoke-test -e TELEGRAM_USER_ID=1 \
  -e HA_MCP_URL=http://127.0.0.1:9/api/mcp/assist -e HA_TOKEN=smoke-test \
  -e GITHUB_REPO=example/lab -e GITHUB_OWNER_LOGIN=example \
  -e ANKI_ACTIVITY_URL=http://127.0.0.1:9/anki/activity \
  -e TZ_DEFAULT=Europe/Berlin \
  -e MCP_LISTEN="127.0.0.1:$mcp_port" -e METRICS_LISTEN="127.0.0.1:$metrics_port" \
  "$loaded")

ready=false
for _ in $(seq 120); do
  if curl -fsS "http://127.0.0.1:$mcp_port/healthz" >/dev/null 2>&1; then ready=true; break; fi
  [ "$(docker inspect -f '{{.State.Running}}' "$container_id")" = true ] || break
  sleep 0.5
done
$ready || { echo 'assistant-tools did not become healthy' >&2; exit 1; }

mcp() {
  curl -fsS -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
    --data "$2" "http://127.0.0.1:$mcp_port$1"
}
mcp /routines/mcp '{"jsonrpc":"2.0","id":1,"method":"tools/list"}' | jq -e '[.result.tools[].name] | sort ==
  ["reminder_create","reminder_done","reminder_list","reminder_update","todo_add","todo_list","todo_update"]' >/dev/null
mcp /routines/mcp '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"reminder_create",
  "arguments":{"title":"Smoke test","at":"2099-01-01T09:00","rrule":"FREQ=DAILY"}}}' |
  jq -e '(.result.isError | not) and (.result.content[0].text | contains("Thu 1 Jan 2099, 09:00, repeats FREQ=DAILY"))' >/dev/null
mcp /status/mcp '{"jsonrpc":"2.0","id":3,"method":"tools/list"}' | jq -e '.result.tools == []' >/dev/null

metrics=$(curl -fsS "http://127.0.0.1:$metrics_port/metrics")
for series in 'assistant_schedules_overdue 0' 'assistant_routine_step_failures_total 0' 'assistant_runs_failed_total 0' \
  'assistant_telegram_last_success_timestamp_seconds 0'; do
  grep -qx "$series" <<<"$metrics" || { echo "metrics lack: $series" >&2; exit 1; }
done

[ "$(docker inspect -f '{{.Config.User}}' "$container_id")" = 10001:10001 ]
docker stop -t 15 "$container_id" >/dev/null
[ "$(docker inspect -f '{{.State.ExitCode}}' "$container_id")" = 0 ] || { echo 'unclean shutdown' >&2; exit 1; }
echo 'PASS: non-root read-only container migrates Postgres, serves MCP tools and metrics, stops cleanly.'
