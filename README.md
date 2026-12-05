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

Every image is built natively on amd64 and arm64 runners and smoke-tested. Outside pull requests,
`scripts/publish-image.sh` pushes `ghcr.io/nsc99/<image>:sha-<commit>` (per architecture, then the multi-arch
manifest), plus `latest` when the push is master's current head. Each workflow runs one build at a time per ref, so
rolling tags stay in order.

| Image | Workflow | Source | Smoke test |
|---|---|---|---|
| `assistant-tools` | `publish-images.yml` | `nix build .#packages.<system>.container` | `scripts/test-container.sh <image-archive>` |
| `nanobot` | `publish-upstream-images.yml` | `HKUDS/nanobot` at the pinned commit of a release tag, `NANOBOT_CHANNELS=telegram` | `scripts/test-nanobot.sh` |
| `cronometer-mcp` | `publish-upstream-images.yml` | `nsc99/cronometer-api-mcp` at the pinned commit | `scripts/test-cronometer-mcp.sh` |

- `publish-upstream-images.yml` runs only when it, an upstream smoke test or `publish-image.sh` changes, or by
  `workflow_dispatch`. The upstream Dockerfiles install unlocked dependencies, so a rebuild can change the image;
  unrelated commits must not move their `latest`. Base-image fixes therefore arrive with a pin bump or a manual run.
- Upstream sources are pinned by commit, never by tag, since a third-party tag can be re-pointed. The `version` key
  only feeds the `org.opencontainers.image.version` label.
- Both upstream images publish only after every build leg passes, so a failing leg of one holds back the other.
- Smoke tests: nanobot starts through the root entrypoint and as uid 1000 (as in lab) and has the Telegram channel's
  dependencies. cronometer-mcp lists its tools without credentials (the client logs in lazily) as non-root on a
  read-only root filesystem, and `CRONOMETER_MCP_TOOLS` narrows `tools/list` to exactly the lab allow-list.
- The packages are public so lab pulls without credentials. A new GHCR package starts private and only its settings
  page can make it public, so publishing fails its anonymous-pull check until someone does.

Renovate bumps the pins through the `# renovate:` lines in the workflow: for nanobot the commit and `version`
together (github-tags with digest), for cronometer-mcp the head of its branch. When bumping `cronometer-mcp`, check
that the allow-list in `scripts/test-cronometer-mcp.sh` and lab's `CRONOMETER_MCP_TOOLS` still match tools that exist.
