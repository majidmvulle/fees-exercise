-- A bill's columns describe two state machines: status (open -> closed) and charge_status (null while open, then
-- pending -> succeeded or failed). The workflow only ever writes consistent rows; these constraints make the database
-- refuse any other, whoever writes it.

alter table bills
    add constraint bills_status_known check (status in ('open', 'closed')),
    add constraint bills_close_reason_known check (close_reason in ('requested', 'period_ended')),
    add constraint bills_charge_status_known check (charge_status in ('pending', 'succeeded', 'failed')),
    -- An open bill has not closed, so nothing about its close or charge is known yet.
    add constraint bills_open_has_no_close check (
        status <> 'open'
        or (close_reason is null and closed_at is null and charge_status is null and charge_completed_at is null)
    ),
    -- A closed bill says why and when it closed, and is being charged or has been.
    add constraint bills_closed_has_close check (
        status <> 'closed' or (close_reason is not null and closed_at is not null and charge_status is not null)
    ),
    -- A charge has a completion time exactly when it has an outcome.
    add constraint bills_charge_completed_with_outcome check (
        (coalesce(charge_status, '') in ('succeeded', 'failed')) = (charge_completed_at is not null)
    );
