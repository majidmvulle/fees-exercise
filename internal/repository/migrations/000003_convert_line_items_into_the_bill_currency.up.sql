-- A customer has one bill per month, totalled in the bill's currency_code. A fee in another currency is converted into
-- it when it is added: amount_minor and currency_code are the converted amount, and each line item also keeps the
-- amount it was submitted with and the rate it was converted at. Line items stored before this held fees in the bill's
-- currency, so their original amount is their amount, at a rate of 1.

alter table bills_line_items
    add column original_amount_minor  bigint,
    add column original_currency_code varchar(3),
    -- Units of the bill's currency one unit of the original currency was worth, exactly as the provider wrote it.
    add column exchange_rate          numeric not null default 1,
    -- When the provider published exchange_rate; null when no conversion was needed.
    add column exchange_rate_at       timestamptz;

update bills_line_items set original_amount_minor = amount_minor, original_currency_code = currency_code;

alter table bills_line_items
    alter column original_amount_minor set not null,
    alter column original_currency_code set not null,
    alter column exchange_rate drop default,
    add constraint bills_line_items_original_amount_positive check (original_amount_minor > 0),
    add constraint bills_line_items_exchange_rate_positive check (exchange_rate > 0);

-- GetCurrentBill no longer takes a currency: a customer's open bills, latest period first.
drop index bills_open_customer_currency_period_idx;
create index bills_open_customer_period_idx on bills (customer_id, period_start_at desc) where status = 'open';
