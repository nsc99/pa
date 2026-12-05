# pa

Personal assistant for the lab cluster: `assistant-tools` and container images. See AGENTS.md.

## assistant-tools

One Go process next to nanobot in the `assistant` pod. It serves MCP tools to nanobot and fires reminders on its own,
so reminders keep working when the AI provider is down.

| Listener | Path | What |
|---|---|---|
| `MCP_LISTEN` (default `127.0.0.1:8080`) | `/routines/mcp` | MCP (streamable HTTP, stateless, JSON responses): `reminder_*`, `todo_*`, `routine_*` |
| | `/status/mcp` | MCP, read-only status tools for checks (none yet) |
| | `/healthz` | 200 when Postgres answers, else 503 |
| `METRICS_LISTEN` (default `:9090`) | `/metrics` | Prometheus |
| | `/healthz` | same check; the one kubelet probes (readiness), since `MCP_LISTEN` is loopback-only |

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

### Routines

- Tools: `routine_draft`, `routine_approve`, `routine_list`, `routine_cancel`. Steps: a Home Assistant tool call
  (`tool` + `args`, names as HA lists them, e.g. `intent__HassTurnOff`), `wait` (all waits together at most 2h),
  `only_if` (`name`, optional `area`, `state` or `above`/`below`; unmet ends the run without error), `message`.
  `on_error` is `continue` or `stop`. At most 20 steps, no loops, no variables.
- `routine_draft` checks every tool against HA's current tool list and JSON schema and resolves each condition to one
  entity through `homeassistant__GetLiveContext`. The preview with a 4-letter code goes straight to Telegram through
  the outbox; the model gets only the draft number. `routine_approve` needs that code; 5 wrong codes discard the draft.
  A draft with `replaces` deactivates the old version when it is approved.
- The scheduler turns a due occurrence into a `routine_runs` row and advances `next_at` in one transaction; an
  occurrence more than 30 min late is skipped with a message. Runs execute in the background. Each step is written to
  `step_results` before (`started`) and after its effect. HA calls are not cancelled on shutdown (20 s timeout), so
  their result is recorded.
- After a restart: an HA call recorded as `started` without a result is not repeated; the run stops with a message.
  A wait resumes until its stored end. A run that cannot continue within 30 min is stopped with a message.
- A failed step sends the step and the error; `assistant_routine_step_failures_total` counts it.
  `assistant_runs_failed_total` counts skipped, stopped and interrupted runs.
- The HA client opens one MCP session per operation, without the standalone SSE stream and without retries (a retried
  POST could switch a device twice).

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
