package workflow

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
	moneypb "google.golang.org/genproto/googleapis/type/money"

	feesv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/v1"
	workflowv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/workflow/v1"
)

//go:generate go tool mockgen -source=activities.go -destination=mocks_activities_test.go -package=workflow_test -mock_names=billStore=MockBillStore,paymentProvider=MockPaymentProvider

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

// ErrPaymentDeclined is returned by a payment provider when the charge was refused and retrying cannot help.
var ErrPaymentDeclined = errors.New("payment declined")

// billStore keeps the durable copy of bills that reads are served from. Every method must be idempotent: Temporal
// retries activities, so each call can arrive more than once.
type billStore interface {
	// InsertBill stores a newly opened bill.
	InsertBill(ctx context.Context, bill *feesv1.Bill) error
	// RecordLineItem stores the line item and sets the bill's total and line item count, in one transaction. It
	// keeps the total from the highest count it has seen, so an older retry never overwrites a newer total.
	RecordLineItem(ctx context.Context, item *feesv1.LineItem, total *moneypb.Money, lineItemCount int64) error
	// FinaliseBill stores the closed bill and deletes any stored line item whose ID is not in lineItemIDs.
	FinaliseBill(ctx context.Context, bill *feesv1.Bill, lineItemIDs []string) error
	// RecordBillCharge stores the bill's charge status and when the charge completed.
	RecordBillCharge(ctx context.Context, bill *feesv1.Bill) error
}

// paymentProvider charges a closed bill's total to the customer. Charge must be idempotent on the bill's ID, so a
// retried charge never takes the money twice.
type paymentProvider interface {
	Charge(ctx context.Context, bill *feesv1.Bill) error
}

// Activities are the bill workflow's side effects: storage writes and the charge.
type Activities struct {
	store    billStore
	payments paymentProvider
}

// NewActivities returns the bill workflow's activities, writing to store and charging through payments.
func NewActivities(store billStore, payments paymentProvider) *Activities {
	return &Activities{store: store, payments: payments}
}

// RecordBill stores a newly opened bill.
func (a *Activities) RecordBill(ctx context.Context, bill *feesv1.Bill) error {
	if err := a.store.InsertBill(ctx, bill); err != nil {
		return fmt.Errorf("storing bill %s: %w", bill.GetId(), err)
	}

	return nil
}

// RecordLineItem stores a line item together with the bill totals that include it.
func (a *Activities) RecordLineItem(ctx context.Context, input *workflowv1.RecordLineItemInput) error {
	err := a.store.RecordLineItem(ctx, input.GetLineItem(), input.GetTotal(), input.GetLineItemCount())
	if err != nil {
		return fmt.Errorf("storing line item %s: %w", input.GetLineItem().GetId(), err)
	}

	return nil
}

// FinaliseBill stores the closed bill as the workflow holds it, dropping stored line items the workflow never
// accepted.
func (a *Activities) FinaliseBill(ctx context.Context, input *workflowv1.FinaliseBillInput) error {
	if err := a.store.FinaliseBill(ctx, input.GetBill(), input.GetLineItemIds()); err != nil {
		return fmt.Errorf("finalising bill %s: %w", input.GetBill().GetId(), err)
	}

	return nil
}

// ChargeBill charges the bill's total. A declined payment fails at once instead of being retried.
func (a *Activities) ChargeBill(ctx context.Context, bill *feesv1.Bill) error {
	err := a.payments.Charge(ctx, bill)
	if errors.Is(err, ErrPaymentDeclined) {
		return temporal.NewNonRetryableApplicationError("payment declined", ErrorTypePaymentDeclined, err)
	}

	if err != nil {
		return fmt.Errorf("charging bill %s: %w", bill.GetId(), err)
	}

	return nil
}

// RecordBillCharge stores the outcome of the bill's charge.
func (a *Activities) RecordBillCharge(ctx context.Context, bill *feesv1.Bill) error {
	if err := a.store.RecordBillCharge(ctx, bill); err != nil {
		return fmt.Errorf("storing charge for bill %s: %w", bill.GetId(), err)
	}

	return nil
}

// storageActivityOptions are for writes a caller is waiting on: retried briefly, then reported as unavailable.
func storageActivityOptions() workflow.ActivityOptions {
	return workflow.ActivityOptions{
		StartToCloseTimeout: storageAttemptTimeout,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    storageFirstRetry,
			BackoffCoefficient: retryBackoffCoefficient,
			MaximumAttempts:    storageMaxAttempts,
		},
	}
}

// durableActivityOptions are for writes no caller is waiting on: retried until they succeed.
func durableActivityOptions() workflow.ActivityOptions {
	return workflow.ActivityOptions{
		StartToCloseTimeout: durableAttemptTimeout,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    durableFirstRetry,
			BackoffCoefficient: retryBackoffCoefficient,
			MaximumInterval:    durableMaxRetryInterval,
		},
	}
}

// chargeActivityOptions retry the charge with backoff until window has passed.
func chargeActivityOptions(window time.Duration) workflow.ActivityOptions {
	return workflow.ActivityOptions{
		StartToCloseTimeout:    chargeAttemptTimeout,
		ScheduleToCloseTimeout: window,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    chargeFirstRetry,
			BackoffCoefficient: retryBackoffCoefficient,
			MaximumInterval:    chargeMaxRetryInterval,
		},
	}
}
