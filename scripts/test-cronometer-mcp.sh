#!/usr/bin/env bash
# Smoke test for the cronometer-mcp image, without credentials: the Cronometer
# client logs in lazily, so listing tools works with placeholder values. Runs
# non-root on a read-only root filesystem like lab, and checks that
# CRONOMETER_MCP_TOOLS narrows tools/list to exactly the lab allow-list.
set -euo pipefail
image=${1:?image reference required}
allowed=search_foods,get_food_details,get_recent_foods,get_frequent_foods,import_recipe,add_recipe,update_recipe,add_custom_food,add_food_entry,update_food_entry,remove_food_entry,get_food_log,get_daily_nutrition,get_macro_targets
port=18080
container_id=
cleanup() {
  if [ -n "$container_id" ]; then docker logs "$container_id"; docker rm -f "$container_id" >/dev/null; fi
}
trap cleanup EXIT
container_id=$(docker run -d --user 1000:1000 --read-only --tmpfs /cache --tmpfs /tmp \
  -p "127.0.0.1:$port:8080" \
  -e CRONOMETER_USERNAME=smoke@example.invalid -e CRONOMETER_PASSWORD=smoke \
  -e XDG_CACHE_HOME=/cache -e CRONOMETER_MCP_TOOLS="$allowed" "$image")
base=http://127.0.0.1:$port
for _ in {1..120}; do
  if curl -fsS "$base/healthz" >/dev/null 2>&1; then break; fi
  [ "$(docker inspect -f '{{.State.Running}}' "$container_id")" = true ]
  sleep 0.5
done
curl -fsS "$base/healthz" >/dev/null

# Streamable HTTP answers either JSON or one SSE event; print the JSON-RPC body.
rpc() {
  curl -fsS --max-time 60 "$base/mcp" -H 'Content-Type: application/json' \
    -H 'Accept: application/json, text/event-stream' "$@" \
    | sed -n -e 's/^data: //p' -e t -e '/^{/p'
}
headers=$(mktemp)
rpc -D "$headers" -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"smoke","version":"0"}}}' \
  | jq -e '.result.serverInfo.name' >/dev/null
session=$(sed -n 's/^[Mm]cp-[Ss]ession-[Ii]d: *//p' "$headers" | tr -d '\r')
rm -f "$headers"
[ -n "$session" ]
rpc -H "Mcp-Session-Id: $session" -H 'Mcp-Protocol-Version: 2025-06-18' \
  -d '{"jsonrpc":"2.0","method":"notifications/initialized"}' >/dev/null
tools=$(rpc -H "Mcp-Session-Id: $session" -H 'Mcp-Protocol-Version: 2025-06-18' \
  -d '{"jsonrpc":"2.0","id":2,"method":"tools/list"}' | jq -r '[.result.tools[].name] | sort | join(",")')
expected=$(tr , '\n' <<<"$allowed" | sort | paste -sd , -)
if [ "$tools" != "$expected" ]; then
  echo "tools/list mismatch: got $tools, want $expected" >&2
  exit 1
fi
echo 'PASS: non-root cronometer-mcp serves exactly the allow-listed tools.'
