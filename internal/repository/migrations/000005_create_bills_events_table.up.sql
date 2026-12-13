-- Every change of a bill's state, appended in the same transaction as the change. bills holds only the latest state,
-- and Temporal deletes a bill's workflow history once its retention period ends: this table is the lasting record of
-- how each bill reached its state. Rows are only ever inserted.

create table bills_events (
    id              bigint generated always as identity primary key,
    bill_id         uuid        not null references bills (id),
    -- What happened: 'opened', 'closed', 'charge_succeeded' or 'charge_failed'. Each happens at most once per bill.
    event           varchar(32) not null,
    -- The bill's state just after the event, in the same encoding as bills.
    status          varchar(32) not null,
    close_reason    varchar(32),
    charge_status   varchar(32),
    total_minor     bigint      not null,
    line_item_count bigint      not null,
    -- When the event happened, by the workflow's clock; recorded_at is when this row was stored.
    occurred_at     timestamptz not null,
    recorded_at     timestamptz not null default now(),

    constraint bills_events_event_known check (event in ('opened', 'closed', 'charge_succeeded', 'charge_failed')),
    -- A retried write finds its event already here and adds nothing.
    constraint bills_events_once_per_bill unique (bill_id, event)
);

create function bills_events_refuse_change() returns trigger language plpgsql as $$
begin
    raise exception 'bills_events is append-only: % is not allowed', tg_op;
end;
$$;

create trigger bills_events_no_update_or_delete before update or delete on bills_events
    for each row execute function bills_events_refuse_change();

create trigger bills_events_no_truncate before truncate on bills_events
    for each statement execute function bills_events_refuse_change();
