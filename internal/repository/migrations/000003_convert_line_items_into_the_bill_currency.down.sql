drop index bills_open_customer_period_idx;
create index bills_open_customer_currency_period_idx on bills (customer_id, currency_code, period_start_at desc)
    where status = 'open';

alter table bills_line_items
    drop constraint bills_line_items_exchange_rate_positive,
    drop constraint bills_line_items_original_amount_positive,
    drop column exchange_rate_at,
    drop column exchange_rate,
    drop column original_currency_code,
    drop column original_amount_minor;
