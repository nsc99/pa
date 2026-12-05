# pa

Personal assistant for the lab cluster: `assistant-tools` and container images. See AGENTS.md.

## assistant-tools

One Go process next to nanobot in the `assistant` pod. It serves MCP tools to nanobot and fires reminders on its own,
so reminders keep working when the AI provider is down.

| Listener | Path | What |
|---|---|---|
| `MCP_LISTEN` (default `127.0.0.1:8080`) | `/routines/mcp` | MCP (streamable HTTP, stateless, JSON responses): `reminder_*`, `todo_*`, `routine_*` |
| | `/status/mcp` | MCP, read-only: `github_open_items`, `anki_activity` |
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
- `reminder_done` only acknowledges: it stops nagging and finishes a one-off; a repeating reminder keeps its schedule.
  Skipping one occurrence is `reminder_update {skip_next: true}`, stopping for good `{cancel: true}`.
- The outbox sender delivers in id order to `TELEGRAM_USER_ID` as plain text. A crash between Telegram's reply and the
  `sent_at` update repeats the message once (accepted). A message Telegram rejects
  with 400 (e.g. too long) is marked `failed_at` with its `error`, counted in `assistant_outbox_failed_total` and
  skipped; 429, 5xx and network errors block the queue and are retried with backoff. Texts are truncated to 4096
  UTF-16 units.
- `assistant_telegram_last_success_timestamp_seconds` moves when a message was delivered, or when `getMe` succeeded
  (about once a minute) while nothing was waiting; a stuck queue therefore lets it go stale.
- `assistant_schedules_overdue` is computed from the database on every scrape, so a stuck scheduler shows up.
- `github_open_items` lists open issues and pull requests of `GITHUB_REPO` through the public API without a token
  (60 requests/hour per IP unauthenticated). Each item has number, kind (`issue`/`pr`), label names, opened date, age
  in days and an author class: `owner`, `renovate` (`renovate[bot]`) or `other`. Titles and bodies are never decoded or
  returned, and no other login is returned. More than 1000 open items is an error, not a truncated list.
- `anki_activity` reads `ANKI_ACTIVITY_URL` (anker's `/activity`, default window 365 days) and returns today's reviews
  for `study_day`, the streak and the last 7 days. `stale` or `sync_ok: false` means the counts may be out of date; the
  exporter answers 503 until it has a first snapshot.

### Routines

- Tools: `routine_draft`, `routine_approve`, `routine_list`, `routine_cancel`. Steps: a Home Assistant tool call
  (`tool` + `args`, names as HA lists them, e.g. `intent__HassTurnOff`), `wait` (all waits together at most 2h),
  `only_if` (`name`, optional `area`, `state` or `above`/`below`; unmet ends the run without error), `message`.
  `on_error` is `continue` or `stop`. At most 20 steps, no loops, no variables.
- `routine_draft` checks every tool against HA's current tool list and JSON schema and resolves each condition to one
  entity through `homeassistant__GetLiveContext`. Each step's `args` are at most 500 bytes of JSON, and a draft whose
  preview exceeds 3800 UTF-16 units is rejected, so Telegram never truncates it. A HA tool whose input schema
  assistant-tools cannot resolve fails only the steps that use it.
- Two Telegram messages go out through the outbox in one transaction: the preview, ending in
  `To approve, write: approve <id> <code from the next message>`, and a separate message with the 4-letter code
  ("type it, do not reply to this message"). The model gets only the draft number. `routine_approve` needs that code;
  5 wrong codes discard the draft.
- A draft expires 24 h after `drafted_at`: approval is refused and the draft discarded, and the scheduler discards
  expired drafts on every tick. At most 3 drafts wait at a time; a further `routine_draft` is refused and names them.
- Remaining risk: nanobot puts the text of a replied-to bot message into the model input. A reply to the preview
  carries no code, but a reply to the code message hands the code to the model, which could then approve on its own,
  within the 24 h before the draft expires. Type the code; never use Reply on the code message.
- A draft with `replaces` deactivates the old version when it is approved. If the old version is no longer active
  (already replaced or cancelled), approval is refused and the draft is discarded.
- `routine_cancel` stops future runs and ends a run in progress (`outcome` `cancelled`): the runner stops at its next
  step boundary, including the end of a wait. A Home Assistant call already in flight finishes.
- The scheduler turns a due occurrence into a `routine_runs` row and advances `next_at` in one transaction; an
  occurrence more than 30 min late is skipped with a message. Runs execute in the background. Each step is written to
  `step_results` before (`started`) and after its effect. HA calls are not cancelled on shutdown (20 s timeout), so
  their result is recorded.
- A routine whose stored time zone or rule no longer decodes runs its due occurrence, is deactivated, and the user
  gets a message that it will not run again. `routine_list` shows the invalid zone or rule.
- After a restart: an HA call recorded as `started` without a result is not repeated; the run stops with a message.
  A wait resumes until its stored end. A run that cannot continue within 30 min is stopped with a message.
- A failed step sends the step and the error; `assistant_routine_step_failures_total` counts it.
  `assistant_runs_failed_total` counts skipped, stopped and interrupted runs.
- The HA client opens one MCP session per operation, without the standalone SSE stream and without retries (a retried
  POST could switch a device twice).

### Metrics

| Metric | Meaning |
|---|---|
| `assistant_telegram_last_success_timestamp_seconds` | gauge: last delivered message, or last successful `getMe` while the queue was empty |
| `assistant_schedules_overdue` | gauge: active schedules due more than 5 min ago that have not fired |
| `assistant_outbox_failed_total` | counter: outbox rows Telegram rejected with 400; they are skipped, not retried |
| `assistant_routine_step_failures_total`, `assistant_runs_failed_total` | counters for routines |

A wrong `TELEGRAM_USER_ID` makes Telegram answer 400 (chat not found), so every message fails. The queue still
empties and `getMe` keeps succeeding, so the Telegram gauge stays fresh: only `assistant_outbox_failed_total` shows
it, and the lab alerts on that counter. After fixing the cause, queue the wrongly failed rows again:

```sql
update outbox set failed_at = null, error = null
where failed_at is not null and sent_at is null and failed_at > '<time the problem started>';
```

The sender picks them up on its next poll (within 5 s), in id order.

### Schema

`internal/db/migrations/0001_init.sql` is the blueprint schema. Columns whose meaning is not obvious:

| Column | Meaning |
|---|---|
| `schedules.kind` | `reminder`; `routine` (approved HA steps in `steps`, runs only once `approved_at` is set); `check` (prompt for the model in `instruction`, last report in `last_result`) |
| `schedules.replaces` | an edit of a routine creates a new row and deactivates the old one |
| `schedules.next_at` | next fire; null once a one-off has fired |
| `schedules.rrule` | null for a one-off, else `DTSTART;TZID=<zone>:<local>\nRRULE:<body>` |
| `schedules.nag_every`, `nag_at` | reminder: repeat interval until done, and the next repeat (cleared by done) |
| `routine_runs.step_results` | one entry per step, written before the next step starts |
| `schedules.approval_code`, `approval_attempts`, `drafted_at` | routine draft: code sent only to Telegram, wrong tries so far, and when it was drafted (expires after 24 h) (0002) |
| `routine_runs.due_at`, `finished_at`, `outcome` | the occurrence a run is for; null `finished_at` while in progress; `ok`, `errors`, `failed`, `interrupted`, `skipped`, `cancelled` (0002) |
| `outbox.ref` | what a message is about, e.g. `schedule:12` |
| `outbox.failed_at`, `error` | Telegram rejected the row for good (400); delivery moved on |

### Design notes

- Times: the binary embeds `time/tzdata` because the image has no zoneinfo. A zone is validated on write; a reminder
  whose stored zone no longer loads fires once at its stored instant with a note, is logged, and does not repeat.
- Secrets never reach logs or errors: net/http's `*url.Error` quotes the Bot API URL with the token, so the Telegram
  client unwraps it; pgx parse errors can quote `DATABASE_URL`, so `db.Open` replaces the message. Config errors name
  the variable, never the value.
- The pool is capped at 4 connections (the shared CNPG cluster allows 100 in total). Migrations run in file-name order
  in one transaction under an advisory lock, so concurrent starts are safe.
- MCP endpoints are stateless with JSON responses: an assistant-tools restart does not invalidate nanobot's MCP
  session, and the tools never call back into the client. Both endpoints advertise the tools capability, so
  `tools/list` works on an endpoint without tools.
- The scheduler's first tick runs at start, which catches up on everything missed during downtime. One failing job
  does not stop the others. At most 100 reminders fire per tick; the rest fire on the next one.
- `Sender.Notify` wakes the sender at once unless it is backing off after an error (backoff doubles from the 5 s poll
  up to 5 min; a 429 waits for `retry_after`).
- Tests (`internal/dbtest`): each test package starts its own cluster with `initdb` in a temporary directory, Unix
  socket only, and each test gets a fresh migrated database. `PG*` variables are removed from the environment of
  `initdb`/`pg_ctl` so they cannot redirect the cluster, and the socket directory falls back to `/tmp` when `TMPDIR`
  is too long for a Unix socket path (about 104 bytes on macOS). Tests never skip for lack of a database.
- `scripts/test-container.sh IMAGE_ARCHIVE` (Linux + Docker) starts a throwaway Postgres on 127.0.0.1 and the image
  with synthetic configuration, a read-only root filesystem and no capabilities. Telegram's host name points at
  127.0.0.1, so no request leaves the machine. It re-runs itself in `nix develop` when `initdb` is missing.
- The image (`.#container`) holds only the static binary and CA certificates: no shell, no writable paths, user
  10001. `-race` in the tests needs cgo; the binary itself is built without it.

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
