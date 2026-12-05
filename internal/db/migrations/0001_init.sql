-- Schema from the assistant blueprint: schedules, routine_runs, todos, outbox.

create table schedules (
  id          bigint generated always as identity primary key,
  kind        text not null check (kind in ('reminder', 'routine', 'check')),
  title       text not null,
  instruction text,                             -- check: prompt for the model
  steps       jsonb,                            -- routine: approved steps
  replaces    bigint references schedules,      -- an edit creates a new row and deactivates the old one
  approved_at timestamptz,                      -- routine: runs only once approved
  next_at     timestamptz,                      -- null once a one-off has fired
  rrule       text,                             -- null = one-off; DTSTART;TZID=...\nRRULE:...
  tz          text not null default 'Europe/Berlin',
  nag_every   interval,                         -- reminder: repeat until done
  nag_at      timestamptz,                      -- next repeat, cleared by done
  last_result text,                             -- check: what was reported last time
  active      boolean not null default true
);

create index schedules_due on schedules (least(next_at, nag_at)) where active;

create table routine_runs (
  id           bigint generated always as identity primary key,
  schedule_id  bigint not null references schedules,
  started_at   timestamptz not null default now(),
  step_results jsonb not null default '[]'     -- one entry per step, written before the next step starts
);

create table outbox (
  id                  bigint generated always as identity primary key,
  text                text not null,
  buttons             jsonb,
  ref                 text,                     -- schedule:12
  telegram_message_id bigint,
  sent_at             timestamptz,
  failed_at           timestamptz,              -- Telegram rejected it for good (400); delivery moved on
  error               text                      -- Telegram's error for a failed row
);

create index outbox_pending on outbox (id) where sent_at is null and failed_at is null;

create table todos (
  id      bigint generated always as identity primary key,
  title   text not null,
  due_on  date,
  done_at timestamptz
);
