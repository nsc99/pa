#!/usr/bin/env bash
set -euo pipefail
image=${1:?image archive required}
if ! command -v initdb >/dev/null || ! command -v sqlite3 >/dev/null; then
  exec nix develop "$(dirname "$0")/.." --command bash "$0" "$@"
fi
repo=$(cd "$(dirname "$0")/.." && pwd)

pg_port=55433
port=18081
workspace=$(mktemp -d /tmp/assistant-overview-smoke.XXXXXX)
container_id=
writers=()
cleanup() {
  if [ -n "$container_id" ]; then
    docker logs "$container_id" || true
    docker rm -f "$container_id" >/dev/null || true
  fi
  exec 3>&- 4>&- 2>/dev/null || true
  for pid in "${writers[@]}"; do wait "$pid" 2>/dev/null || true; done
  pg_ctl -D "$workspace/pg" -m immediate -w stop >/dev/null 2>&1 || true
  rm -rf "$workspace"
}
trap cleanup EXIT

unset PGHOST PGPORT PGDATABASE PGUSER PGPASSWORD PGSERVICE PGSERVICEFILE PGOPTIONS
initdb -D "$workspace/pg" --auth=trust --username=assistant --locale=C --encoding=UTF8 >/dev/null
pg_ctl -D "$workspace/pg" -l "$workspace/pg.log" -w \
  -o "-F -k $workspace -c listen_addresses=127.0.0.1 -p $pg_port" start >/dev/null
psql() { command psql -h 127.0.0.1 -p "$pg_port" -U assistant -v ON_ERROR_STOP=1 -q "$@"; }
psql -d postgres -c "create role assistant_overview login" -c "create database assistant"
for migration in "$repo"/internal/db/migrations/*.sql; do psql -d assistant -f "$migration"; done
psql -d assistant -c "insert into schedules (kind, title, next_at, approval_code) values ('reminder', 'Smoke reminder', now() + interval '1 hour', 'QQQQ')" \
  -c "insert into todos (title) values ('Smoke todo')"

data=$workspace/nanobot
id=0123456789abcdef0123456789abcdef
mkdir -p "$data/workspace/.nanobot" "$data/sessions/$id"
printf '%s\n' "$id" >"$data/workspace/.nanobot/workspace-id"
start=$(date -u +%Y-%m-%dT%H:%M:%S.000000+00:00)
start_ms=$(($(date +%s) * 1000))
mkfifo "$workspace/usage" "$workspace/sessions"
sqlite3 "$data/llm_usage.sqlite3" <"$workspace/usage" &
writers+=($!)
exec 3>"$workspace/usage"
sqlite3 "$data/sessions/$id/sessions.sqlite3" <"$workspace/sessions" &
writers+=($!)
exec 4>"$workspace/sessions"
cat >&3 <<SQL
.timeout 250
PRAGMA journal_mode = WAL;
CREATE TABLE llm_calls (id INTEGER PRIMARY KEY, started_at_ms INTEGER NOT NULL, duration_ms INTEGER NOT NULL,
  provider TEXT NOT NULL, model TEXT NOT NULL, source TEXT NOT NULL, stream INTEGER NOT NULL, finish_reason TEXT NOT NULL,
  input_tokens INTEGER, output_tokens INTEGER, total_tokens INTEGER, cache_read_tokens INTEGER, cache_write_tokens INTEGER,
  reported_tokens INTEGER, estimated_tokens INTEGER, generation_ms INTEGER, measured_output_tokens INTEGER, ttft_ms INTEGER,
  timed_requests INTEGER, error_status_code INTEGER, error_kind TEXT);
INSERT INTO llm_calls (started_at_ms, duration_ms, provider, model, source, stream, finish_reason, input_tokens, output_tokens,
  cache_read_tokens, cache_write_tokens) VALUES ($((start_ms + 100)), 900, 'anthropic', 'smoke-model', 'user', 1, 'stop', 1234, 80, 0, 0);
SQL
cat >&4 <<SQL
.timeout 250
PRAGMA journal_mode = WAL;
CREATE TABLE sessions (key TEXT PRIMARY KEY, created_at TEXT NOT NULL, updated_at TEXT NOT NULL, metadata TEXT NOT NULL,
  provider_state TEXT, last_archived INTEGER NOT NULL, revision INTEGER NOT NULL, generation TEXT NOT NULL,
  title TEXT NOT NULL, preview TEXT NOT NULL, visible_updated_at TEXT);
CREATE TABLE messages (session_key TEXT NOT NULL REFERENCES sessions(key) ON DELETE CASCADE, position INTEGER NOT NULL,
  record TEXT NOT NULL, PRIMARY KEY (session_key, position));
INSERT INTO sessions VALUES ('telegram:1', '$start', '$start', '{}', NULL, 0, 0, 'g', '', '', NULL);
INSERT INTO messages VALUES ('telegram:1', 0, json_object('role', 'user', 'content', 'Smoke message', 'timestamp', '$start'));
INSERT INTO messages VALUES ('telegram:1', 1, json_object('role', 'assistant', 'content', 'SMOKE-BOT-REPLY', 'latency_ms', 2000));
SQL
for wal in "$data/llm_usage.sqlite3-wal" "$data/sessions/$id/sessions.sqlite3-wal"; do
  for _ in $(seq 50); do [ -s "$wal" ] && break; sleep 0.1; done
  [ -s "$wal" ] || { echo "the writer left no WAL at $wal" >&2; exit 1; }
done
chmod -R a+rX,go-w "$data"

loaded=$(docker load --input "$image" | sed -n 's/^Loaded image: //p')
[ -n "$loaded" ] || { echo "no tagged image in $image" >&2; exit 1; }
container_id=$(docker run -d --network host --read-only --cap-drop ALL --security-opt no-new-privileges \
  -v "$data:/nanobot:ro" \
  -e DATABASE_URL="postgres://assistant_overview@127.0.0.1:$pg_port/assistant?sslmode=disable" \
  -e LISTEN="127.0.0.1:$port" \
  -e EMBED_FRAME_ANCESTOR=https://lab.example.org \
  -e MODEL_PRICES='{"smoke-model":[{"input":1,"cache_write":1.25,"cache_read":0.1,"output":5}]}' \
  "$loaded")

ready=false
for _ in $(seq 60); do
  if curl -fsS "http://127.0.0.1:$port/healthz" >/dev/null 2>&1; then ready=true; break; fi
  [ "$(docker inspect -f '{{.State.Running}}' "$container_id")" = true ] || break
  sleep 0.5
done
$ready || { echo 'assistant-overview did not become healthy' >&2; exit 1; }

page() { curl -fsS "http://127.0.0.1:$port/"; }
expect() {
  local body=$1 phase=$2
  shift 2
  for want in "$@"; do
    grep -qF "$want" <<<"$body" || { echo "page lacks $want ($phase)" >&2; exit 1; }
  done
}
refuse() {
  local body=$1 phase=$2
  shift 2
  for leak in "$@"; do
    if grep -qF "$leak" <<<"$body"; then echo "page shows $leak ($phase)" >&2; exit 1; fi
  done
}
body=$(page)
expect "$body" 'live writers' 'Smoke reminder' 'Smoke todo' 'Smoke message' '1.2k / 80' '0.0016'
refuse "$body" 'live writers' 'SMOKE-BOT-REPLY' 'QQQQ' 'Could not read' 'not reachable' 'not running'
headers=$(curl -fsS -D - -o /dev/null "http://127.0.0.1:$port/embed")
grep -qi "^content-security-policy:.*frame-ancestors https://lab.example.org" <<<"$headers" || { echo "embed CSP missing" >&2; exit 1; }
exec 3>&- 4>&-
for pid in "${writers[@]}"; do wait "$pid"; done
writers=()
[ ! -e "$data/llm_usage.sqlite3-wal" ] || { echo 'the writer did not remove its WAL on close' >&2; exit 1; }
body=$(page)
expect "$body" 'writers closed' 'Smoke reminder' 'nanobot is not running: llm_usage.sqlite3' 'nanobot is not running: sessions.sqlite3'
refuse "$body" 'writers closed' 'Could not read'

[ "$(docker inspect -f '{{.Config.User}}' "$container_id")" = 1000:1000 ]
docker stop -t 15 "$container_id" >/dev/null
[ "$(docker inspect -f '{{.State.ExitCode}}' "$container_id")" = 0 ] || { echo 'unclean shutdown' >&2; exit 1; }
echo 'PASS: non-root read-only container reads Postgres as the reader role and live nanobot SQLite through a read-only mount, and reports closed databases.'
