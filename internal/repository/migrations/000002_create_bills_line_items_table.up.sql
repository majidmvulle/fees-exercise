-- Line items of a bill, in the bill's currency. Amounts are minor units of currency_code.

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
