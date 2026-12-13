alter table bills
    drop constraint bills_charge_completed_with_outcome,
    drop constraint bills_closed_has_close,
    drop constraint bills_open_has_no_close,
    drop constraint bills_charge_status_known,
    drop constraint bills_close_reason_known,
    drop constraint bills_status_known;
