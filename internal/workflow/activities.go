package workflow

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.temporal.io/sdk/temporal"

	"github.com/majidmvulle/fees-exercise/internal/models"
)

//go:generate go tool mockgen -destination=mocks_activities_test.go -package=workflow_test . BillStore,PaymentProvider

// Retry settings. Storage writes a caller waits on give up after about a second, so the API can answer UNAVAILABLE
// promptly; writes no caller waits on retry until they succeed; the charge backs off to 10s between attempts.
const (
	storageAttemptTimeout   = 5 * time.Second
	storageFirstRetry       = 200 * time.Millisecond
	storageMaxAttempts      = 3
	durableAttemptTimeout   = 10 * time.Second
	durableFirstRetry       = time.Second
	durableMaxRetryInterval = time.Minute
	chargeAttemptTimeout    = 10 * time.Second
	chargeFirstRetry        = time.Second
	chargeMaxRetryInterval  = 10 * time.Second
	retryBackoffCoefficient = 2
)

// ErrPaymentDeclined is returned by a PaymentProvider when the charge was refused and retrying cannot help.
var ErrPaymentDeclined = errors.New("payment declined")

// BillStore keeps the durable copy of bills that reads are served from. Every method must be idempotent: Temporal
// retries activities, so each call can arrive more than once.
type BillStore interface {
	// InsertBill stores a newly opened bill.
	InsertBill(ctx context.Context, bill models.Bill) error
	// RecordLineItem stores the line item and sets the bill's total and line item count, in one transaction. It
	// keeps the total from the highest count it has seen, so an older retry never overwrites a newer total.
	RecordLineItem(ctx context.Context, item models.LineItem, total models.Money, lineItemCount int64) error
	// FinaliseBill stores the closed bill and deletes any stored line item whose ID is not in lineItemIDs.
	FinaliseBill(ctx context.Context, bill models.Bill, lineItemIDs []uuid.UUID) error
	// RecordBillCharge stores the bill's charge status and when the charge completed.
	RecordBillCharge(ctx context.Context, bill models.Bill) error
}

// PaymentProvider charges a closed bill's total to the customer. Charge must be idempotent on the bill's ID, so a
// retried charge never takes the money twice.
type PaymentProvider interface {
	Charge(ctx context.Context, bill models.Bill) error
}

// Activities are the bill workflow's side effects: storage writes and the charge.
type Activities struct {
	store    BillStore
	payments PaymentProvider
}

// RecordLineItemInput is what RecordLineItem stores: the new line item and the bill totals that include it.
type RecordLineItemInput struct {
	LineItem      models.LineItem `json:"line_item"`
	Total         models.Money    `json:"total"`
	LineItemCount int64           `json:"line_item_count"`
}

// FinaliseBillInput is the closed bill and the IDs of every line item it holds.
type FinaliseBillInput struct {
	Bill        models.Bill `json:"bill"`
	LineItemIDs []uuid.UUID `json:"line_item_ids"`
}

// NewActivities returns the bill workflow's activities, writing to store and charging through payments.
func NewActivities(store BillStore, payments PaymentProvider) *Activities {
	return &Activities{store: store, payments: payments}
}

// RecordBill stores a newly opened bill.
func (a *Activities) RecordBill(ctx context.Context, bill models.Bill) error {
	if err := a.store.InsertBill(ctx, bill); err != nil {
		return fmt.Errorf("storing bill %s: %w", bill.ID, err)
	}

	return nil
}

// RecordLineItem stores a line item together with the bill totals that include it.
func (a *Activities) RecordLineItem(ctx context.Context, input RecordLineItemInput) error {
	if err := a.store.RecordLineItem(ctx, input.LineItem, input.Total, input.LineItemCount); err != nil {
		return fmt.Errorf("storing line item %s: %w", input.LineItem.ID, err)
	}

	return nil
}

// FinaliseBill stores the closed bill as the workflow holds it, dropping stored line items the workflow never
// accepted.
func (a *Activities) FinaliseBill(ctx context.Context, input FinaliseBillInput) error {
	if err := a.store.FinaliseBill(ctx, input.Bill, input.LineItemIDs); err != nil {
		return fmt.Errorf("finalising bill %s: %w", input.Bill.ID, err)
	}

	return nil
}

// ChargeBill charges the bill's total. A declined payment fails at once instead of being retried.
func (a *Activities) ChargeBill(ctx context.Context, bill models.Bill) error {
	err := a.payments.Charge(ctx, bill)
	if errors.Is(err, ErrPaymentDeclined) {
		return temporal.NewNonRetryableApplicationError("payment declined", ErrorTypePaymentDeclined, err)
	}

	if err != nil {
		return fmt.Errorf("charging bill %s: %w", bill.ID, err)
	}

	return nil
}

// RecordBillCharge stores the outcome of the bill's charge.
func (a *Activities) RecordBillCharge(ctx context.Context, bill models.Bill) error {
	if err := a.store.RecordBillCharge(ctx, bill); err != nil {
		return fmt.Errorf("storing charge for bill %s: %w", bill.ID, err)
	}

	return nil
}

// storageActivityOptions are for writes a caller is waiting on: retried briefly, then reported as unavailable.
func storageActivityOptions() ActivityOptions {
	return ActivityOptions{
		StartToCloseTimeout: storageAttemptTimeout,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    storageFirstRetry,
			BackoffCoefficient: retryBackoffCoefficient,
			MaximumAttempts:    storageMaxAttempts,
		},
	}
}

// durableActivityOptions are for writes no caller is waiting on: retried until they succeed.
func durableActivityOptions() ActivityOptions {
	return ActivityOptions{
		StartToCloseTimeout: durableAttemptTimeout,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    durableFirstRetry,
			BackoffCoefficient: retryBackoffCoefficient,
			MaximumInterval:    durableMaxRetryInterval,
		},
	}
}

// chargeActivityOptions retry the charge with backoff until window has passed.
func chargeActivityOptions(window time.Duration) ActivityOptions {
	return ActivityOptions{
		StartToCloseTimeout:    chargeAttemptTimeout,
		ScheduleToCloseTimeout: window,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    chargeFirstRetry,
			BackoffCoefficient: retryBackoffCoefficient,
			MaximumInterval:    chargeMaxRetryInterval,
		},
	}
}
