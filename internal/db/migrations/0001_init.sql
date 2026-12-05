
create table schedules (
  id          bigint generated always as identity primary key,
  kind        text not null check (kind in ('reminder', 'routine', 'check')),
  title       text not null,
  instruction text,
  steps       jsonb,
  replaces    bigint references schedules,
  approved_at timestamptz,
  next_at     timestamptz,
  rrule       text,
  tz          text not null default 'Europe/Berlin',
  nag_every   interval,
  nag_at      timestamptz,
  last_result text,
  active      boolean not null default true
);

create index schedules_due on schedules (least(next_at, nag_at)) where active;

create table routine_runs (
  id           bigint generated always as identity primary key,
  schedule_id  bigint not null references schedules,
  started_at   timestamptz not null default now(),
  step_results jsonb not null default '[]'
);

create table outbox (
  id                  bigint generated always as identity primary key,
  text                text not null,
  buttons             jsonb,
  ref                 text,
  telegram_message_id bigint,
  sent_at             timestamptz,
  failed_at           timestamptz,
  error               text
);

create index outbox_pending on outbox (id) where sent_at is null and failed_at is null;

create table todos (
  id      bigint generated always as identity primary key,
  title   text not null,
  due_on  date,
  done_at timestamptz
);
