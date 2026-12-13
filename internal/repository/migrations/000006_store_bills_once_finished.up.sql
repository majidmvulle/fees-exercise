-- Bills are no longer mirrored while open. The bill workflow is the only copy of an open bill; once it has closed and
-- charged the bill, it stores the bill, its line items and its lifecycle events here in one transaction, and the API
-- reads it here from then on. So this table holds only closed bills, each written once, and no query looks for open
-- ones any more.

drop index bills_open_customer_period_idx;

comment on table bills is
    'Finished bills: closed and charged. The bill workflow stores each once, with its line items and events, in one '
    'transaction; while a bill is open its workflow is its only copy.';

comment on table bills_events is
    'Each bill''s lifecycle (opened, closed, charge outcome), stored with the finished bill. Rows are only ever inserted.';
