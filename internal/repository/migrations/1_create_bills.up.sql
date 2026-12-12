-- Bills and their line items, mirrored from the bill workflows. Temporal decides every change; these tables hold
-- each acknowledged change before the client hears of it, and keep closed bills after Temporal's retention ends.
--
-- Enum columns hold the value's `key` option from fees/v1/bill.proto (such as 'open'), not its number or full name.
-- Money is in minor units of currency_code (cents for USD, baisa for OMR).

CREATE TABLE bills (
    id                    UUID PRIMARY KEY,
    customer_id           VARCHAR(64)  NOT NULL,
    currency_code         VARCHAR(3)   NOT NULL,
    status                VARCHAR(32)  NOT NULL,
    period_start_at       TIMESTAMPTZ  NOT NULL,
    period_end_at         TIMESTAMPTZ  NOT NULL,
    close_grace_period_ns BIGINT       NOT NULL,
    total_minor           BIGINT       NOT NULL DEFAULT 0,
    -- Rises with every recorded line item, so it also versions total_minor: an older write never replaces a newer one.
    line_item_count       BIGINT       NOT NULL DEFAULT 0,
    close_reason          VARCHAR(32),
    created_at            TIMESTAMPTZ  NOT NULL,
    closed_at             TIMESTAMPTZ,
    charge_status         VARCHAR(32),
    charge_completed_at   TIMESTAMPTZ,

    CONSTRAINT bills_period_valid CHECK (period_end_at > period_start_at),
    CONSTRAINT bills_grace_not_negative CHECK (close_grace_period_ns >= 0),
    CONSTRAINT bills_total_not_negative CHECK (total_minor >= 0),
    CONSTRAINT bills_line_item_count_not_negative CHECK (line_item_count >= 0)
);

-- ListBills, newest period first, for one customer or for all.
CREATE INDEX bills_customer_period_idx ON bills (customer_id, period_start_at DESC, id DESC);
CREATE INDEX bills_period_idx ON bills (period_start_at DESC, id DESC);

-- GetCurrentBill: a customer's open bills, latest period first.
CREATE INDEX bills_open_customer_period_idx ON bills (customer_id, period_start_at DESC) WHERE status = 'open';

CREATE TABLE bills_line_items (
    id              UUID PRIMARY KEY,
    bill_id         UUID         NOT NULL REFERENCES bills (id),
    idempotency_key VARCHAR(128) NOT NULL,
    description     VARCHAR(256) NOT NULL,
    amount_minor    BIGINT       NOT NULL,
    currency_code   VARCHAR(3)   NOT NULL,
    created_at      TIMESTAMPTZ  NOT NULL,

    CONSTRAINT bills_line_items_amount_positive CHECK (amount_minor > 0),
    -- A retried add finds its earlier row here instead of inserting a second one.
    CONSTRAINT bills_line_items_idempotency_key_unique UNIQUE (bill_id, idempotency_key)
);

-- ListBillLineItems, in the order they were added: line item IDs are UUIDv7, so ID order is time order.
CREATE INDEX bills_line_items_bill_id_idx ON bills_line_items (bill_id, id);
