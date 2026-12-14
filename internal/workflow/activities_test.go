package workflow_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"go.opentelemetry.io/otel/codes"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.uber.org/mock/gomock"
	moneypb "google.golang.org/genproto/googleapis/type/money"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"sdk.encore.dev/v2/tracing/tracingtest"

	feesv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/v1"
	workflowv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/workflow/v1"
	"github.com/majidmvulle/fees-exercise/internal/exchange"
	"github.com/majidmvulle/fees-exercise/internal/workflow"
)

//nolint:paralleltest // The span recorder is process-wide, so the test can't share the process with another one.
func TestActivities_StoreBillTracesEachAttempt(t *testing.T) {
	spans := tracingtest.Install(t)

	ctrl := gomock.NewController(t)
	store := NewMockBillStore(ctrl)
	activities := workflow.NewActivities(store, NewMockPaymentProvider(ctrl), NewMockExchangeRates(ctrl))

	var suite testsuite.WorkflowTestSuite

	env := suite.NewTestActivityEnvironment()
	env.RegisterActivity(activities)

	bill := newBill(t)

	store.EXPECT().StoreBill(gomock.Any(), gomock.Any(), gomock.Any()).Return(errDatabase)

	if _, err := env.ExecuteActivity(activities.StoreBill, &workflowv1.StoreBillInput{Bill: bill}); err == nil {
		t.Fatal("StoreBill succeeded, want the store's error")
	}

	span := spans.Find(t, "store_bill")

	if id, _ := span.Attr("bill.id"); id.AsString() != bill.GetId() {
		t.Errorf("span bill.id = %q, want %q", id.AsString(), bill.GetId())
	}

	if attempt, _ := span.Attr("attempt"); attempt.AsInt64() != 1 {
		t.Errorf("span attempt = %d, want 1", attempt.AsInt64())
	}

	if span.StatusCode != codes.Error {
		t.Errorf("span status = %v, want an error", span.StatusCode)
	}
}

//nolint:paralleltest // The span recorder is process-wide, so the test can't share the process with another one.
func TestActivities_ChargeBillTracesEachAttempt(t *testing.T) {
	spans := tracingtest.Install(t)

	ctrl := gomock.NewController(t)
	payments := NewMockPaymentProvider(ctrl)
	activities := workflow.NewActivities(NewMockBillStore(ctrl), payments, NewMockExchangeRates(ctrl))

	var suite testsuite.WorkflowTestSuite

	env := suite.NewTestActivityEnvironment()
	env.RegisterActivity(activities)

	bill := newBill(t)

	payments.EXPECT().Charge(gomock.Any(), gomock.Any()).Return(errors.New("provider timed out"))

	if _, err := env.ExecuteActivity(activities.ChargeBill, bill); err == nil {
		t.Fatal("ChargeBill succeeded, want the provider's error")
	}

	span := spans.Find(t, "charge_bill")

	if id, _ := span.Attr("bill.id"); id.AsString() != bill.GetId() {
		t.Errorf("span bill.id = %q, want %q", id.AsString(), bill.GetId())
	}

	if attempt, _ := span.Attr("attempt"); attempt.AsInt64() != 1 {
		t.Errorf("span attempt = %d, want 1", attempt.AsInt64())
	}

	if span.StatusCode != codes.Error {
		t.Errorf("span status = %v, want an error", span.StatusCode)
	}
}

func TestActivities_StoreBillPassesTheFinishedBillToTheStore(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	store := NewMockBillStore(ctrl)
	activities := workflow.NewActivities(store, NewMockPaymentProvider(ctrl), NewMockExchangeRates(ctrl))

	bill := newBill(t)
	item := &feesv1.LineItem{Id: "0194f2a0-0000-7000-8000-000000000001", IdempotencyKey: "stored-fee"}

	store.EXPECT().StoreBill(gomock.Any(), protoEq(bill), gomock.Len(1)).Return(nil)
	store.EXPECT().StoreBill(gomock.Any(), gomock.Any(), gomock.Any()).Return(errDatabase)

	input := &workflowv1.StoreBillInput{Bill: bill, LineItems: []*feesv1.LineItem{item}}
	if err := activities.StoreBill(t.Context(), input); err != nil {
		t.Errorf("StoreBill: %v", err)
	}

	if err := activities.StoreBill(t.Context(), input); !errors.Is(err, errDatabase) {
		t.Errorf("StoreBill error = %v, want it to wrap %v", err, errDatabase)
	}
}

func TestActivities_ChargeBill(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		chargeErr    error
		wantErr      bool
		wantDeclined bool
	}{
		{name: "charged"},
		{
			name: "declined, not retried", chargeErr: fmt.Errorf("card: %w", workflow.ErrPaymentDeclined),
			wantErr: true, wantDeclined: true,
		},
		{name: "transient, retried", chargeErr: errors.New("provider timed out"), wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctrl := gomock.NewController(t)
			payments := NewMockPaymentProvider(ctrl)
			activities := workflow.NewActivities(NewMockBillStore(ctrl), payments, NewMockExchangeRates(ctrl))
			bill := newBill(t)

			payments.EXPECT().Charge(gomock.Any(), protoEq(bill)).Return(tt.chargeErr)

			err := activities.ChargeBill(t.Context(), bill)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ChargeBill error = %v, want error %t", err, tt.wantErr)
			}

			var appErr *temporal.ApplicationError

			declined := errors.As(err, &appErr) && appErr.Type() == workflow.ErrorTypePaymentDeclined &&
				appErr.NonRetryable()
			if declined != tt.wantDeclined {
				t.Errorf("ChargeBill error = %v, want non-retryable %s: %t", err, workflow.ErrorTypePaymentDeclined,
					tt.wantDeclined)
			}
		})
	}
}

func TestBillID(t *testing.T) {
	t.Parallel()

	periodStart := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	dubai := time.FixedZone("GST", 4*60*60)

	id := workflow.BillID(customerID, periodStart)

	if len(id) != 36 || id[14] != '5' {
		t.Errorf("BillID = %q, want a UUIDv5", id)
	}

	if again := workflow.BillID(customerID, periodStart); again != id {
		t.Errorf("BillID is not deterministic: %s then %s", id, again)
	}

	if sameInstant := workflow.BillID(customerID, periodStart.In(dubai)); sameInstant != id {
		t.Errorf("BillID depends on the time zone: %s for UTC, %s for GST", id, sameInstant)
	}

	others := map[string]string{
		"other customer": workflow.BillID("cust_43", periodStart),
		"other period":   workflow.BillID(customerID, periodStart.AddDate(0, 1, 0)),
	}

	for name, other := range others {
		if other == id {
			t.Errorf("%s: BillID collides with %s", name, id)
		}
	}
}

func TestActivities_ConvertAmount(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	rates := NewMockExchangeRates(ctrl)
	activities := workflow.NewActivities(NewMockBillStore(ctrl), NewMockPaymentProvider(ctrl), rates)
	published := time.Date(2026, 12, 13, 0, 2, 32, 0, time.UTC)

	rates.EXPECT().Rate(gomock.Any(), gel, usd).Return(exchange.Rate{Value: rateGELToUSD, PublishedAt: published}, nil)

	result, err := activities.ConvertAmount(t.Context(), &workflowv1.ConvertAmountInput{
		Amount: &moneypb.Money{CurrencyCode: gel, Units: 10}, CurrencyCode: usd,
	})
	if err != nil {
		t.Fatalf("ConvertAmount: %v", err)
	}

	want := &workflowv1.ConvertAmountResult{
		Amount:         &moneypb.Money{CurrencyCode: usd, Units: 3, Nanos: 850_000_000},
		ExchangeRate:   rateGELToUSD,
		ExchangeRateAt: timestamppb.New(published),
	}
	if !proto.Equal(result, want) {
		t.Errorf("ConvertAmount = %v, want %v", result, want)
	}
}

func TestActivities_ConvertAmountFails(t *testing.T) {
	t.Parallel()

	large := &moneypb.Money{CurrencyCode: gel, Units: 90_000_000_000}
	// GEL 0.01 is USD 0.00385, which rounds to zero cents.
	tiny := &moneypb.Money{CurrencyCode: gel, Nanos: 10_000_000}

	tests := []struct {
		name             string
		amount           *moneypb.Money
		rate             exchange.Rate
		rateErr          error
		wantNonRetryable string // The error type of a failure that isn't retried, or empty for one that is.
	}{
		{name: "provider down, retried", amount: large, rateErr: exchange.ErrUnavailable},
		{
			name: "no rate for the pair, not retried", amount: large, rateErr: exchange.ErrUnsupportedPair,
			wantNonRetryable: workflow.ErrorTypeInvalidLineItem,
		},
		{
			name: "provider sent a bad rate, not retried", amount: large, rate: exchange.Rate{Value: "-1"},
			wantNonRetryable: workflow.ErrorTypeExchangeRateUnavailable,
		},
		{
			name: "result too large, not retried", amount: large, rate: exchange.Rate{Value: "1000000000000"},
			wantNonRetryable: workflow.ErrorTypeInvalidLineItem,
		},
		{
			name: "result rounds to zero, not retried", amount: tiny, rate: exchange.Rate{Value: rateGELToUSD},
			wantNonRetryable: workflow.ErrorTypeInvalidLineItem,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctrl := gomock.NewController(t)
			rates := NewMockExchangeRates(ctrl)
			activities := workflow.NewActivities(NewMockBillStore(ctrl), NewMockPaymentProvider(ctrl), rates)

			rates.EXPECT().Rate(gomock.Any(), gel, usd).Return(tt.rate, tt.rateErr)

			_, err := activities.ConvertAmount(t.Context(), &workflowv1.ConvertAmountInput{
				Amount: tt.amount, CurrencyCode: usd,
			})
			if err == nil {
				t.Fatal("ConvertAmount succeeded, want an error")
			}

			if nonRetryable := nonRetryableType(err); nonRetryable != tt.wantNonRetryable {
				t.Errorf("ConvertAmount error = %v, non-retryable type %q, want %q", err, nonRetryable,
					tt.wantNonRetryable)
			}
		})
	}
}

// nonRetryableType returns the type of err if it is a non-retryable application error, or empty if it isn't.
func nonRetryableType(err error) string {
	var appErr *temporal.ApplicationError
	if errors.As(err, &appErr) && appErr.NonRetryable() {
		return appErr.Type()
	}

	return ""
}

func TestWorkflowID(t *testing.T) {
	t.Parallel()

	id := workflow.BillID(customerID, startTime)
	if got, want := workflow.WorkflowID(id), "bill-"+id; got != want {
		t.Errorf("WorkflowID = %q, want %q", got, want)
	}
}

// protoEq matches a protobuf message equal to want.
func protoEq(want proto.Message) gomock.Matcher {
	return gomock.Cond(func(got any) bool {
		message, ok := got.(proto.Message)

		return ok && proto.Equal(message, want)
	})
}
