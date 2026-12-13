package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	moneypb "google.golang.org/genproto/googleapis/type/money"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/timestamppb"
	"sdk.encore.dev/v2/storage/postgres"

	feesv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/v1"
	"github.com/majidmvulle/fees-exercise/internal/money"
)

// Events in a bill's lifecycle, as bills_events.event stores them.
const (
	eventOpened          = "opened"
	eventClosed          = "closed"
	eventChargeSucceeded = "charge_succeeded"
	eventChargeFailed    = "charge_failed"
)

// errBillMissing is returned when a write targets a bill that was never stored.
var errBillMissing = errors.New("bill is not stored")

// chargeEvents are the events of the charge outcomes that end a bill's lifecycle.
var chargeEvents = map[feesv1.ChargeStatus]string{
	feesv1.ChargeStatus_CHARGE_STATUS_SUCCEEDED: eventChargeSucceeded,
	feesv1.ChargeStatus_CHARGE_STATUS_FAILED:    eventChargeFailed,
}

// InsertBill stores a newly opened bill and its opened event. Storing it again changes nothing.
func (s *Store) InsertBill(ctx context.Context, bill *feesv1.Bill) error {
	status, err := enumKey(bill.GetStatus())
	if err != nil {
		return err
	}

	total, err := money.MinorUnits(bill.GetTotal())
	if err != nil {
		return fmt.Errorf("bill total: %w", err)
	}

	return s.inTransaction(ctx, func(tx *postgres.Tx) error {
		_, err := tx.Exec(ctx, `
			insert into bills (id, customer_id, currency_code, status, period_start_at, period_end_at,
				close_grace_period_ns, total_minor, line_item_count, created_at)
			values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
			on conflict (id) do nothing`,
			bill.GetId(), bill.GetCustomerId(), bill.GetCurrencyCode(), status,
			bill.GetPeriodStartAt().AsTime(), bill.GetPeriodEndAt().AsTime(),
			bill.GetCloseGracePeriod().AsDuration().Nanoseconds(), total, bill.GetLineItemCount(),
			bill.GetCreatedAt().AsTime())
		if err != nil {
			return fmt.Errorf("inserting bill %s: %w", bill.GetId(), err)
		}

		return appendEvent(ctx, tx, bill.GetId(), eventOpened, bill.GetCreatedAt().AsTime())
	})
}

// RecordLineItem stores a line item and sets its bill's total and line item count, in one transaction.
//
// A row already stored under the same idempotency key is replaced with this one. Normally that is a retry of the
// same write. It can also be a row whose write committed while the workflow saw it fail: the workflow then gave the
// item a new ID, and its version must win, or closing the bill would delete the item as an orphan.
//
// The total moves only forward: it is set unless the stored count is already higher, so a late retry of an older
// write never replaces a newer total.
//
// A write to a closed bill fails with ErrBillClosed and changes nothing. The workflow closes a bill only after every
// accepted line item is stored, so such a write is a stale attempt that committed late, after Temporal had given up
// on it; storing it would put an item on the invoice that the workflow doesn't have.
func (s *Store) RecordLineItem(
	ctx context.Context, item *feesv1.LineItem, total *moneypb.Money, lineItemCount int64,
) error {
	amount, err := money.MinorUnits(item.GetAmount())
	if err != nil {
		return fmt.Errorf("line item amount: %w", err)
	}

	original, rate := originalAmount(item)

	originalMinor, err := money.MinorUnits(original)
	if err != nil {
		return fmt.Errorf("line item original amount: %w", err)
	}

	totalMinor, err := money.MinorUnits(total)
	if err != nil {
		return fmt.Errorf("bill total: %w", err)
	}

	return s.inTransaction(ctx, func(tx *postgres.Tx) error {
		if err := lockOpenBill(ctx, tx, item.GetBillId()); err != nil {
			return err
		}

		_, err := tx.Exec(ctx, `
			insert into bills_line_items (id, bill_id, idempotency_key, description, amount_minor, currency_code,
				created_at, original_amount_minor, original_currency_code, exchange_rate, exchange_rate_at)
			values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10::text::numeric, $11)
			on conflict (bill_id, idempotency_key) do update set
				id = excluded.id,
				description = excluded.description,
				amount_minor = excluded.amount_minor,
				currency_code = excluded.currency_code,
				created_at = excluded.created_at,
				original_amount_minor = excluded.original_amount_minor,
				original_currency_code = excluded.original_currency_code,
				exchange_rate = excluded.exchange_rate,
				exchange_rate_at = excluded.exchange_rate_at`,
			item.GetId(), item.GetBillId(), item.GetIdempotencyKey(), item.GetDescription(), amount,
			item.GetAmount().GetCurrencyCode(), item.GetCreatedAt().AsTime(), originalMinor,
			original.GetCurrencyCode(), rate, optionalTime(item.GetExchangeRateAt()))
		if err != nil {
			return fmt.Errorf("upserting line item %s: %w", item.GetId(), err)
		}

		_, err = tx.Exec(ctx, `
			update bills set total_minor = $2, line_item_count = $3
			where id = $1 and line_item_count <= $3`,
			item.GetBillId(), totalMinor, lineItemCount)
		if err != nil {
			return fmt.Errorf("updating total of bill %s: %w", item.GetBillId(), err)
		}

		return nil
	})
}

// FinaliseBill stores the closed bill and its closed event, and deletes its line items whose IDs are not in
// lineItemIDs: rows committed for adds the workflow saw fail, which the client never retried. The stored bill then
// matches the invoice exactly.
//
// A charge outcome already stored is kept, so a late retry cannot move the charge back to PENDING.
func (s *Store) FinaliseBill(ctx context.Context, bill *feesv1.Bill, lineItemIDs []string) error {
	keys, err := enumKeys(bill.GetStatus(), bill.GetCloseReason(), bill.GetChargeStatus())
	if err != nil {
		return err
	}

	total, err := money.MinorUnits(bill.GetTotal())
	if err != nil {
		return fmt.Errorf("bill total: %w", err)
	}

	return s.inTransaction(ctx, func(tx *postgres.Tx) error {
		result, err := tx.Exec(ctx, `
			update bills set
				status = $2,
				close_reason = $3,
				closed_at = $4,
				total_minor = $5,
				line_item_count = $6,
				charge_status = case when charge_status in ('succeeded', 'failed') then charge_status else $7 end
			where id = $1`,
			bill.GetId(), keys[0], keys[1], optionalTime(bill.GetClosedAt()), total, bill.GetLineItemCount(), keys[2])
		if err != nil {
			return fmt.Errorf("finalising bill %s: %w", bill.GetId(), err)
		}

		if result.RowsAffected() == 0 {
			return fmt.Errorf("finalising bill %s: %w", bill.GetId(), errBillMissing)
		}

		// A nil slice would be NULL, and "<> all(null)" matches nothing, so an empty bill would keep its orphans.
		if lineItemIDs == nil {
			lineItemIDs = []string{}
		}

		_, err = tx.Exec(ctx, `delete from bills_line_items where bill_id = $1 and id <> all($2::text[]::uuid[])`,
			bill.GetId(), lineItemIDs)
		if err != nil {
			return fmt.Errorf("deleting orphan line items of bill %s: %w", bill.GetId(), err)
		}

		return appendEvent(ctx, tx, bill.GetId(), eventClosed, bill.GetClosedAt().AsTime())
	})
}

// RecordBillCharge stores the bill's charge outcome, when the charge completed, and the charge's event. An outcome
// already stored is final and is kept: a retry finds it there and changes nothing. A bill that is not closed has no
// charge to record, which the database refuses.
func (s *Store) RecordBillCharge(ctx context.Context, bill *feesv1.Bill) error {
	chargeStatus, err := enumKey(bill.GetChargeStatus())
	if err != nil {
		return err
	}

	return s.inTransaction(ctx, func(tx *postgres.Tx) error {
		result, err := tx.Exec(ctx, `
			update bills set charge_status = $2, charge_completed_at = $3
			where id = $1 and coalesce(charge_status, '') not in ('succeeded', 'failed')`,
			bill.GetId(), chargeStatus, optionalTime(bill.GetChargeCompletedAt()))
		if err != nil {
			return fmt.Errorf("recording charge of bill %s: %w", bill.GetId(), err)
		}

		if result.RowsAffected() == 0 {
			return checkBillStored(ctx, tx, bill.GetId())
		}

		event, ok := chargeEvents[bill.GetChargeStatus()]
		if !ok {
			return nil
		}

		return appendEvent(ctx, tx, bill.GetId(), event, bill.GetChargeCompletedAt().AsTime())
	})
}

// appendEvent records that event happened to the bill at occurredAt, with the state the bill's row now holds, so the
// event shows exactly what was committed with it. An event the bill already has is kept as it is.
func appendEvent(ctx context.Context, tx *postgres.Tx, billID, event string, occurredAt time.Time) error {
	_, err := tx.Exec(ctx, `
		insert into bills_events (bill_id, event, status, close_reason, charge_status, total_minor, line_item_count,
			occurred_at)
		select id, $2, status, close_reason, charge_status, total_minor, line_item_count, $3 from bills where id = $1
		on conflict (bill_id, event) do nothing`,
		billID, event, occurredAt)
	if err != nil {
		return fmt.Errorf("recording the %s event of bill %s: %w", event, billID, err)
	}

	return nil
}

// checkBillStored returns errBillMissing unless the bill is stored.
func checkBillStored(ctx context.Context, tx *postgres.Tx, billID string) error {
	var exists bool

	err := tx.QueryRow(ctx, `select exists (select 1 from bills where id = $1)`, billID).Scan(&exists)
	if err != nil {
		return fmt.Errorf("checking bill %s exists: %w", billID, err)
	}

	if !exists {
		return fmt.Errorf("bill %s: %w", billID, errBillMissing)
	}

	return nil
}

// inTransaction runs work in a transaction, committing if it succeeds and rolling back if it fails.
func (s *Store) inTransaction(ctx context.Context, work func(tx *postgres.Tx) error) error {
	tx, err := s.write.Begin(ctx)
	if err != nil {
		return fmt.Errorf("starting transaction: %w", err)
	}

	if err := work(tx); err != nil {
		_ = tx.Rollback() // The work's error is the one worth reporting.

		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing transaction: %w", err)
	}

	return nil
}

// lockOpenBill locks the bill's row for the rest of the transaction, so a close can't commit in between, and fails
// unless the bill is stored and open.
func lockOpenBill(ctx context.Context, tx *postgres.Tx, billID string) error {
	openKey, err := enumKey(feesv1.BillStatus_BILL_STATUS_OPEN)
	if err != nil {
		return err
	}

	var status string

	err = tx.QueryRow(ctx, `select status from bills where id = $1 for update`, billID).Scan(&status)
	if errors.Is(err, postgres.ErrNoRows) {
		return fmt.Errorf("recording line item of bill %s: %w", billID, errBillMissing)
	}

	if err != nil {
		return fmt.Errorf("locking bill %s: %w", billID, err)
	}

	if status != *openKey {
		return fmt.Errorf("recording line item of bill %s: %w", billID, ErrBillClosed)
	}

	return nil
}

// enumKeys returns the stored keys of several enum values, in order.
func enumKeys(values ...protoreflect.Enum) ([]*string, error) {
	keys := make([]*string, 0, len(values))

	for _, value := range values {
		key, err := enumKey(value)
		if err != nil {
			return nil, err
		}

		keys = append(keys, key)
	}

	return keys, nil
}

// originalAmount returns the amount a line item was submitted with and the rate it was converted at. A line item
// accepted before conversion existed has neither: it was in the bill's currency, at a rate of 1.
func originalAmount(item *feesv1.LineItem) (*moneypb.Money, string) {
	if item.GetOriginalAmount() == nil {
		return item.GetAmount(), "1"
	}

	return item.GetOriginalAmount(), item.GetExchangeRate()
}

// optionalTime returns a timestamp as a nullable column value.
func optionalTime(timestamp *timestamppb.Timestamp) *time.Time {
	if timestamp == nil {
		return nil
	}

	t := timestamp.AsTime()

	return &t
}
