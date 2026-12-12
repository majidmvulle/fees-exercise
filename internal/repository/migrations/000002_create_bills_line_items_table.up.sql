-- Line items of a bill, in the bill's currency. Amounts are minor units of currency_code.

create table bills_line_items (
    id              uuid primary key,
    bill_id         uuid         not null references bills (id),
    idempotency_key varchar(128) not null,
    description     varchar(256) not null,
    amount_minor    bigint       not null,
    currency_code   varchar(3)   not null,
    created_at      timestamptz  not null,

    constraint bills_line_items_amount_positive check (amount_minor > 0),
    -- A retried add finds its earlier row here instead of inserting a second one.
    constraint bills_line_items_idempotency_key_unique unique (bill_id, idempotency_key)
);

-- ListBillLineItems, in the order they were added. created_at is the workflow's clock, which never goes back within a
-- bill; the ID breaks ties.
create index bills_line_items_bill_created_idx on bills_line_items (bill_id, created_at, id);
