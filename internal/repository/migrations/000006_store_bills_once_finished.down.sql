comment on table bills_events is null;
comment on table bills is null;

create index bills_open_customer_period_idx on bills (customer_id, period_start_at desc) where status = 'open';
