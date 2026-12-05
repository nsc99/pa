-- Routines: approval of drafts and the outcome of each run.

alter table schedules
  add column approval_code     text,                 -- routine draft: code sent only to Telegram
  add column approval_attempts int not null default 0;

alter table routine_runs
  add column due_at      timestamptz,               -- the occurrence this run is for
  add column finished_at timestamptz,               -- null while the run is in progress
  add column outcome     text check (outcome in ('ok', 'errors', 'failed', 'interrupted', 'skipped'));

create index routine_runs_open on routine_runs (id) where finished_at is null;
create index routine_runs_schedule on routine_runs (schedule_id, id);
