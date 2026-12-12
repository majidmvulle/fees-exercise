-- Bills, mirrored from the bill workflows. Temporal decides every change; this table holds each acknowledged change
-- before the client hears of it, and keeps closed bills after Temporal's retention ends.
--
-- Enum columns hold the value's `key` option (fees/v1/options.proto), such as 'open', not its number or full name.
-- Money is in minor units of currency_code (cents for USD, baisa for OMR).

create table bills (
    id                    uuid primary key,
    customer_id           varchar(64)  not null,
    currency_code         varchar(3)   not null,
    status                varchar(32)  not null,
    period_start_at       timestamptz  not null,
    period_end_at         timestamptz  not null,
    close_grace_period_ns bigint       not null,
    total_minor           bigint       not null default 0,
    -- Rises with every recorded line item, so it also versions total_minor: an older write never replaces a newer one.
    line_item_count       bigint       not null default 0,
    close_reason          varchar(32),
    created_at            timestamptz  not null,
    closed_at             timestamptz,
    charge_status         varchar(32),
    charge_completed_at   timestamptz,

    constraint bills_period_valid check (period_end_at > period_start_at),
    constraint bills_grace_not_negative check (close_grace_period_ns >= 0),
    constraint bills_total_not_negative check (total_minor >= 0),
    constraint bills_line_item_count_not_negative check (line_item_count >= 0)
);

-- ListBills, newest period first, for one customer or for all.
create index bills_customer_period_idx on bills (customer_id, period_start_at desc, id desc);
create index bills_period_idx on bills (period_start_at desc, id desc);

-- GetCurrentBill: a customer's open bills in one currency, latest period first.
create index bills_open_customer_currency_period_idx on bills (customer_id, currency_code, period_start_at desc)
    where status = 'open';
