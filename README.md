# pa

Personal assistant for the lab cluster: `assistant-tools` and container images. See AGENTS.md.

## assistant-tools

One Go process next to nanobot in the `assistant` pod. It serves MCP tools to nanobot and fires reminders on its own,
so reminders keep working when the AI provider is down.

| Listener | Path | What |
|---|---|---|
| `MCP_LISTEN` (default `127.0.0.1:8080`) | `/routines/mcp` | MCP (streamable HTTP, stateless, JSON responses): `reminder_*`, `todo_*` |
| | `/status/mcp` | MCP, read-only: `github_open_items`, `anki_activity` |
| | `/healthz` | 200 when Postgres answers, else 503 |
| `METRICS_LISTEN` (default `:9090`) | `/metrics` | Prometheus |

### Configuration

| Variable | Required | Meaning |
|---|---|---|
| `DATABASE_URL` | yes | Postgres URL; the pool uses at most 4 connections. Migrations are embedded and applied at start. |
| `TELEGRAM_TOKEN` | yes | Bot token (the same bot nanobot polls; assistant-tools only sends) |
| `TELEGRAM_USER_ID` | yes | Numeric chat ID that receives reminders |
| `HA_MCP_URL`, `HA_TOKEN` | yes | Home Assistant MCP (`/api/mcp/assist`), used by routines |
| `GITHUB_REPO`, `GITHUB_OWNER_LOGIN` | yes | `owner/name` and the owner's login, used by status checks |
| `ANKI_ACTIVITY_URL` | yes | anker's `/activity` URL, used by status checks |
| `TZ_DEFAULT` | no (`Europe/Berlin`) | Home time zone for times without `tz` |
| `MCP_LISTEN`, `METRICS_LISTEN` | no | Listen addresses, see above |

### Behaviour

- The model passes local wall-clock times (`YYYY-MM-DDTHH:MM`) and an optional RRULE (without DTSTART). The rule is
  stored as `DTSTART;TZID=<zone>:<local>\nRRULE:<rule>` and evaluated in that zone, so "every day at 8" stays at 08:00
  across DST. Tool results echo the resolved dates ("Thu 10 Dec, 18:00").
- Every 15 s the scheduler fires due reminders: outbox row and the advanced `next_at`/`nag_at` commit in one
  transaction. Messages read `⏰ <title> (#<id>)`; nags `⏰ Still open: <title> (#<id>)`. A reminder that fires more
  than 2 min late (downtime) says `late: was due …`; a repeating one fires once and resumes at its next future
  occurrence.
- The outbox sender delivers in id order to `TELEGRAM_USER_ID` as plain text. A crash between Telegram's reply and the
  `sent_at` update repeats the message once (accepted). A failing message blocks the queue and is retried with backoff.
- `assistant_telegram_last_success_timestamp_seconds` moves when a message was delivered, or when `getMe` succeeded
  (about once a minute) while nothing was waiting; a stuck queue therefore lets it go stale.
- `assistant_schedules_overdue` is computed from the database on every scrape, so a stuck scheduler shows up.
- `github_open_items` lists open issues and pull requests of `GITHUB_REPO` through the public API without a token
  (60 requests/hour per IP unauthenticated). Each item has number, kind (`issue`/`pr`), label names, opened date, age
  in days and an author class: `owner`, `renovate` (`renovate[bot]`) or `other`. Titles and bodies are never read or
  returned, and no other login is returned. More than 1000 open items is an error, not a truncated list.
- `anki_activity` reads `ANKI_ACTIVITY_URL` (anker's `/activity`, default window 365 days) and returns today's reviews
  for `study_day`, the streak and the last 7 days. `stale` or `sync_ok: false` means the counts may be out of date; the
  exporter answers 503 until it has a first snapshot.

### Extending

- MCP tools: `internal/mcpx.Endpoint` is the tool registry of one URL. Add tools in `app.New` with
  `mcp.AddTool(a.Routines.Server, …)` (routines) or on `a.Status.Server` (status checks).
- Scheduled work: add a `scheduler.Job{Name, Fire}` to the scheduler in `app.New`. `Fire(ctx, now)` must commit each
  schedule's effect together with advancing it.
- Messages to the user: `outbox.Enqueue(ctx, tx, text, ref)` inside the transaction, then `Sender.Notify()`.
- Schema changes: a new file `internal/db/migrations/NNNN_name.sql`; never edit an applied one.
- Metrics for routines: `a.Metrics.RoutineStepFailures`, `a.Metrics.RunsFailed`.

## Development

```sh
nix develop --command go test -race ./...   # starts a throwaway Postgres per test package (initdb, Unix socket)
nix develop --command go vet ./...
nix build                                    # binary; runs the tests and vet
nix build .#container                        # Linux only: image assistant-tools:local, user 10001, no shell
bash scripts/test-container.sh ./result      # Linux + Docker: smoke test of the image
```

`PA_TEST_DATABASE_URL` points the tests at an existing server instead; its user must be allowed to create databases.
