grant select (id, kind, title, approved_at, next_at, rrule, tz, nag_every, nag_at, active) on schedules to assistant_overview;
grant select (id, title, due_on, done_at) on todos to assistant_overview;
grant select (id, schedule_id, started_at, due_at, finished_at, outcome) on routine_runs to assistant_overview;
