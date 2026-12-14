package workflow

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/types/known/timestamppb"
	"sdk.encore.dev/v2/tracing"

	feesv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/v1"
	workflowv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/workflow/v1"
	"github.com/majidmvulle/fees-exercise/internal/exchange"
	"github.com/majidmvulle/fees-exercise/internal/money"
)

//go:generate go tool mockgen -source=activities.go -destination=mocks_activities_test.go -package=workflow_test -mock_names=billStore=MockBillStore,paymentProvider=MockPaymentProvider,exchangeRates=MockExchangeRates

// Retry settings. A conversion a caller waits on gives up after a few attempts, so the API can answer UNAVAILABLE
// within its timeout. Charging and storing the finished bill retry until they succeed, backing off to a minute
// between attempts.
const (
	conversionAttemptTimeout = 5 * time.Second
	conversionFirstRetry     = 200 * time.Millisecond
	conversionMaxAttempts    = 3
	durableAttemptTimeout    = 10 * time.Second
	durableFirstRetry        = time.Second
	durableMaxRetryInterval  = time.Minute
	retryBackoffCoefficient  = 2
	// durableWarnAttempts is the ChargeBill or StoreBill attempt from which a failure is logged as a warning: by then
	// it has been failing for about a minute, longer than a restart or failover takes.
	durableWarnAttempts = 6
)

// ErrPaymentDeclined is returned by a payment provider when the charge was refused and retrying cannot help.
var ErrPaymentDeclined = errors.New("payment declined")

// billStore keeps finished bills, which the API reads once their workflows are done. StoreBill must be idempotent:
// Temporal retries activities, so a call can arrive again after an earlier one committed.
type billStore interface {
	// StoreBill stores a finished bill and all its line items, in one transaction.
	StoreBill(ctx context.Context, bill *feesv1.Bill, lineItems []*feesv1.LineItem) error
}

// paymentProvider charges a closed bill's total to the customer. Charge must be idempotent on the bill's ID, so a
// retried charge never takes the money twice.
type paymentProvider interface {
	Charge(ctx context.Context, bill *feesv1.Bill) error
}

// exchangeRates gives the current value of one unit of a currency in another. It fails with
// exchange.ErrUnsupportedPair when it has no rate between them.
type exchangeRates interface {
	Rate(ctx context.Context, from, to string) (exchange.Rate, error)
}

// Activities are the bill workflow's side effects: exchange rates, the charge and storing the finished bill.
type Activities struct {
	store    billStore
	payments paymentProvider
	rates    exchangeRates
}

// NewActivities returns the bill workflow's activities, writing to store, charging through payments and converting
// fees at rates.
func NewActivities(store billStore, payments paymentProvider, rates exchangeRates) *Activities {
	return &Activities{store: store, payments: payments, rates: rates}
}

// ConvertAmount converts a fee into the bill's currency at the current rate. A fee the provider has no rate for,
// whose conversion does not fit, or which is worth less than half the bill currency's minor unit and so rounds to
// zero, fails at once instead of being retried. A zero line item would also never be stored: Postgres requires a
// positive amount, and the finished bill could not be written.
func (a *Activities) ConvertAmount(
	ctx context.Context, input *workflowv1.ConvertAmountInput,
) (*workflowv1.ConvertAmountResult, error) {
	from, to := input.GetAmount().GetCurrencyCode(), input.GetCurrencyCode()

	rate, err := a.rates.Rate(ctx, from, to)
	if errors.Is(err, exchange.ErrUnsupportedPair) {
		return nil, temporal.NewNonRetryableApplicationError("no exchange rate for the fee's currency",
			ErrorTypeInvalidLineItem, err)
	}

	if err != nil {
		return nil, fmt.Errorf("fetching the %s to %s rate: %w", from, to, err)
	}

	value, err := money.ParseRate(rate.Value)
	if err != nil { // A malformed rate parses no better on a retry.
		return nil, temporal.NewNonRetryableApplicationError(fmt.Sprintf("the %s to %s rate", from, to),
			ErrorTypeExchangeRateUnavailable, err)
	}

	converted, err := money.Convert(input.GetAmount(), value, to)
	if err != nil {
		return nil, temporal.NewNonRetryableApplicationError("the fee cannot be converted", ErrorTypeInvalidLineItem,
			err)
	}

	// Convert returns a valid amount in the bill's currency, so MinorUnits cannot fail on it.
	if minorUnits, _ := money.MinorUnits(converted); minorUnits <= 0 {
		return nil, temporal.NewNonRetryableApplicationError(
			fmt.Sprintf("the fee is worth less than the smallest unit of %s", to), ErrorTypeInvalidLineItem, nil)
	}

	return &workflowv1.ConvertAmountResult{
		Amount:         converted,
		ExchangeRate:   rate.Value,
		ExchangeRateAt: timestamppb.New(rate.PublishedAt),
	}, nil
}

// StoreBill stores the finished bill with all its line items. The workflow retries it until it succeeds, however
// long that takes: the bill has been charged, and Postgres is its only lasting record. Each attempt is a span with
// the bill's ID and the attempt number, and from durableWarnAttempts on each failure is also logged as a warning,
// so a bill that can't be stored is seen in traces and logs as well as in the SDK's failure metric.
func (a *Activities) StoreBill(ctx context.Context, input *workflowv1.StoreBillInput) error {
	billID := input.GetBill().GetId()

	attempt := activityAttempt(ctx)

	ctx, span := tracing.Start(ctx, "store_bill")
	defer span.End()

	span.SetAttributes(tracing.String("bill.id", billID), tracing.Int("attempt", int(attempt)))

	if err := a.store.StoreBill(ctx, input.GetBill(), input.GetLineItems()); err != nil {
		span.RecordError(err)

		if attempt >= durableWarnAttempts {
			slog.WarnContext(ctx, "a finished bill still can't be stored; its workflow keeps retrying",
				"bill_id", billID, "attempt", attempt, "error", err)
		}

		return fmt.Errorf("storing bill %s: %w", billID, err)
	}

	return nil
}

// ChargeBill charges the bill's total. A declined payment fails at once instead of being retried. Any other failure,
// a timeout included, leaves the outcome unknown, so the workflow retries it until the provider answers: the provider
// is keyed on the bill's ID, so a retry never takes the money twice. Each attempt is a span with the bill's ID and
// the attempt number, and from durableWarnAttempts on each failure is also logged as a warning, so a charge that
// can't get an answer is seen in traces and logs.
func (a *Activities) ChargeBill(ctx context.Context, bill *feesv1.Bill) error {
	attempt := activityAttempt(ctx)

	ctx, span := tracing.Start(ctx, "charge_bill")
	defer span.End()

	span.SetAttributes(tracing.String("bill.id", bill.GetId()), tracing.Int("attempt", int(attempt)))

	err := a.payments.Charge(ctx, bill)
	if err == nil {
		return nil
	}

	span.RecordError(err)

	if errors.Is(err, ErrPaymentDeclined) {
		return temporal.NewNonRetryableApplicationError("payment declined", ErrorTypePaymentDeclined, err)
	}

	if attempt >= durableWarnAttempts {
		slog.WarnContext(ctx, "a closed bill's charge still has no answer; its workflow keeps retrying",
			"bill_id", bill.GetId(), "attempt", attempt, "error", err)
	}

	return fmt.Errorf("charging bill %s: %w", bill.GetId(), err)
}

// activityAttempt returns the attempt number of the activity running in ctx, or 1 outside Temporal.
func activityAttempt(ctx context.Context) int32 {
	if !activity.IsActivity(ctx) {
		return 1
	}

	return activity.GetInfo(ctx).Attempt
}

// conversionActivityOptions are for a conversion a caller is waiting on: retried briefly, then reported as
// unavailable.
func conversionActivityOptions() workflow.ActivityOptions {
	return workflow.ActivityOptions{
		StartToCloseTimeout: conversionAttemptTimeout,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    conversionFirstRetry,
			BackoffCoefficient: retryBackoffCoefficient,
			MaximumAttempts:    conversionMaxAttempts,
		},
	}
}

// durableActivityOptions are for the charge and the write no caller is waiting on: retried until they succeed, or
// fail with a non-retryable error.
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
