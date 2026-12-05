alter table schedules
  add column approval_code     text,
  add column approval_attempts int not null default 0,
  add column drafted_at        timestamptz;

alter table routine_runs
  add column due_at      timestamptz,
  add column finished_at timestamptz,
  add column outcome     text check (outcome in ('ok', 'errors', 'failed', 'interrupted', 'skipped', 'cancelled'));

create index routine_runs_open on routine_runs (id) where finished_at is null;
create index routine_runs_schedule on routine_runs (schedule_id, id);
