# pa

Personal assistant for the lab cluster: `assistant-tools` and container images. See AGENTS.md.

## assistant-tools

One Go process next to nanobot in the `assistant` pod. It serves MCP tools to nanobot and fires reminders on its own,
so reminders keep working when the AI provider is down.

| Listener | Path | What |
|---|---|---|
| `MCP_LISTEN` (default `127.0.0.1:8080`) | `/routines/mcp` | MCP (streamable HTTP, stateless, JSON responses): `reminder_*`, `todo_*` |
| | `/status/mcp` | MCP, read-only status tools for checks (none yet) |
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

## Images

`.github/workflows/publish-images.yml` builds every image natively on amd64 and arm64 runners, smoke-tests it, and
(outside pull requests) pushes `ghcr.io/nsc99/<image>:sha-<commit>`, plus `latest` for master's head. The packages
are public so lab pulls without credentials; publishing fails until a new package is set to public in its settings.

| Image | Source | Smoke test |
|---|---|---|
| `assistant-tools` | `nix build .#packages.<system>.container` | `scripts/test-container.sh <image-archive>` |
| `nanobot` | `HKUDS/nanobot` at the tag pinned in the workflow, `NANOBOT_CHANNELS=telegram` | `scripts/test-nanobot.sh` |
| `cronometer-mcp` | `nsc99/cronometer-api-mcp` at the commit pinned in the workflow | `scripts/test-cronometer-mcp.sh` |

Renovate bumps the pinned tag and commit via the `# renovate:` comments in the workflow. When bumping
`cronometer-mcp`, check that the allow-list in `scripts/test-cronometer-mcp.sh` and lab's `CRONOMETER_MCP_TOOLS` still
match tools that exist.
