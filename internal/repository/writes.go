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

// errNotFinished is returned when the bill given to StoreBill has not closed and finished charging.
var errNotFinished = errors.New("bill has not finished")

// chargeEvents are the events of the charge outcomes that end a bill's lifecycle.
var chargeEvents = map[feesv1.ChargeStatus]string{
	feesv1.ChargeStatus_CHARGE_STATUS_SUCCEEDED: eventChargeSucceeded,
	feesv1.ChargeStatus_CHARGE_STATUS_FAILED:    eventChargeFailed,
}

// event is one row of bills_events: what happened, the bill's state just after, and when.
type event struct {
	name          string
	status        feesv1.BillStatus
	closeReason   feesv1.CloseReason
	chargeStatus  feesv1.ChargeStatus
	totalMinor    int64
	lineItemCount int64
	occurredAt    time.Time
}

// StoreBill stores a finished bill: closed, charged, with all its line items and the events of its lifecycle, in one
// transaction. It is the only write a bill gets, so a reader finds all of the bill or none of it. Storing it again
// changes nothing.
func (s *Store) StoreBill(ctx context.Context, bill *feesv1.Bill, lineItems []*feesv1.LineItem) error {
	chargeEvent, finished := chargeEvents[bill.GetChargeStatus()]
	if bill.GetStatus() != feesv1.BillStatus_BILL_STATUS_CLOSED || !finished {
		return fmt.Errorf("storing bill %s: %w", bill.GetId(), errNotFinished)
	}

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
			insert into bills (id, customer_id, currency_code, status, period_start_at, period_end_at,
				close_grace_period_ns, total_minor, line_item_count, close_reason, created_at, closed_at, charge_status,
				charge_completed_at)
			values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
			on conflict (id) do nothing`,
			bill.GetId(), bill.GetCustomerId(), bill.GetCurrencyCode(), keys[0], bill.GetPeriodStartAt().AsTime(),
			bill.GetPeriodEndAt().AsTime(), bill.GetCloseGracePeriod().AsDuration().Nanoseconds(), total,
			bill.GetLineItemCount(), keys[1], bill.GetCreatedAt().AsTime(), optionalTime(bill.GetClosedAt()), keys[2],
			optionalTime(bill.GetChargeCompletedAt()))
		if err != nil {
			return fmt.Errorf("inserting bill %s: %w", bill.GetId(), err)
		}

		if result.RowsAffected() == 0 {
			// An earlier attempt committed everything and Temporal retried without hearing so.
			return nil
		}

		return insertContents(ctx, tx, bill, lineItems, lifecycle(bill, total, chargeEvent))
	})
}

// insertContents stores the line items and lifecycle events of a bill being stored.
func insertContents(
	ctx context.Context, tx *postgres.Tx, bill *feesv1.Bill, lineItems []*feesv1.LineItem, events []event,
) error {
	for _, item := range lineItems {
		if err := insertLineItem(ctx, tx, item); err != nil {
			return err
		}
	}

	for _, happened := range events {
		if err := insertEvent(ctx, tx, bill.GetId(), happened); err != nil {
			return err
		}
	}

	return nil
}

// insertLineItem stores one line item of a bill being stored.
func insertLineItem(ctx context.Context, tx *postgres.Tx, item *feesv1.LineItem) error {
	amount, err := money.MinorUnits(item.GetAmount())
	if err != nil {
		return fmt.Errorf("line item amount: %w", err)
	}

	original, rate := originalAmount(item)

	originalMinor, err := money.MinorUnits(original)
	if err != nil {
		return fmt.Errorf("line item original amount: %w", err)
	}

	_, err = tx.Exec(ctx, `
		insert into bills_line_items (id, bill_id, idempotency_key, description, amount_minor, currency_code,
			created_at, original_amount_minor, original_currency_code, exchange_rate, exchange_rate_at)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10::text::numeric, $11)`,
		item.GetId(), item.GetBillId(), item.GetIdempotencyKey(), item.GetDescription(), amount,
		item.GetAmount().GetCurrencyCode(), item.GetCreatedAt().AsTime(), originalMinor, original.GetCurrencyCode(), rate,
		optionalTime(item.GetExchangeRateAt()))
	if err != nil {
		return fmt.Errorf("inserting line item %s: %w", item.GetId(), err)
	}

	return nil
}

// lifecycle returns the events of a finished bill: it opened empty, closed with its total, and its charge ended.
func lifecycle(bill *feesv1.Bill, totalMinor int64, chargeEvent string) []event {
	closed := event{
		name:          eventClosed,
		status:        feesv1.BillStatus_BILL_STATUS_CLOSED,
		closeReason:   bill.GetCloseReason(),
		chargeStatus:  feesv1.ChargeStatus_CHARGE_STATUS_PENDING,
		totalMinor:    totalMinor,
		lineItemCount: bill.GetLineItemCount(),
		occurredAt:    bill.GetClosedAt().AsTime(),
	}

	charged := closed
	charged.name = chargeEvent
	charged.chargeStatus = bill.GetChargeStatus()
	charged.occurredAt = bill.GetChargeCompletedAt().AsTime()

	opened := event{
		name:       eventOpened,
		status:     feesv1.BillStatus_BILL_STATUS_OPEN,
		occurredAt: bill.GetCreatedAt().AsTime(),
	}

	return []event{opened, closed, charged}
}

// insertEvent records one event of a bill's lifecycle.
func insertEvent(ctx context.Context, tx *postgres.Tx, billID string, happened event) error {
	keys, err := enumKeys(happened.status, happened.closeReason, happened.chargeStatus)
	if err != nil {
		return err
	}

	_, err = tx.Exec(ctx, `
		insert into bills_events (bill_id, event, status, close_reason, charge_status, total_minor, line_item_count,
			occurred_at)
		values ($1, $2, $3, $4, $5, $6, $7, $8)`,
		billID, happened.name, keys[0], keys[1], keys[2], happened.totalMinor, happened.lineItemCount,
		happened.occurredAt)
	if err != nil {
		return fmt.Errorf("recording the %s event of bill %s: %w", happened.name, billID, err)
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
