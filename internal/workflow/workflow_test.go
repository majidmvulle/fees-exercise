package workflow_test

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/mock"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	sdkworkflow "go.temporal.io/sdk/workflow"
	moneypb "google.golang.org/genproto/googleapis/type/money"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	feesv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/v1"
	workflowv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/workflow/v1"
	"github.com/majidmvulle/fees-exercise/internal/money"
	"github.com/majidmvulle/fees-exercise/internal/workflow"
)

const (
	customerID  = "cust_42"
	gracePeriod = 24 * time.Hour
	feeText     = "fee"
	usd         = "USD"
	gel         = "GEL"
	// rateGELToUSD is the rate the tests convert lari to dollars at.
	rateGELToUSD = "0.385"
)

var (
	startTime   = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	periodEnd   = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	errDatabase = errors.New("database unavailable")
	rateTime    = time.Date(2026, 11, 30, 0, 2, 32, 0, time.UTC)
)

// billTest drives one workflow run in Temporal's test environment, with every activity mocked.
type billTest struct {
	t          *testing.T
	env        *testsuite.TestWorkflowEnvironment
	activities *workflow.Activities
	input      *workflowv1.BillWorkflowInput
	finalised  *workflowv1.FinaliseBillInput
}

// updateOutcome is what happened to one Update.
type updateOutcome struct {
	rejected error
	result   any
	err      error
	done     bool
}

func TestBillWorkflow_ClosesOnSignalAndChargesTheTotal(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.allowStorageAndCharge()

	initialise := bt.updateAt(time.Minute, workflow.UpdateInitialise, "init")
	first := bt.addAt(2*time.Minute, "fee-1", "Wire fee", usdAmount(t, 1500))
	second := bt.addAt(3*time.Minute, "fee-2", "FX markup", usdAmount(t, 250))
	bt.signalCloseAt(time.Hour)

	bill := bt.run()

	assertCompleted(t, initialise)
	assertCompleted(t, first)
	assertCompleted(t, second)

	if !resultOf[*workflowv1.InitialiseResult](t, initialise).GetCreated() {
		t.Error("first Initialise reported created = false, want true")
	}

	assertTotal(t, bill.GetTotal(), 1750)
	assertBillClosed(t, bill, feesv1.CloseReason_CLOSE_REASON_REQUESTED, feesv1.ChargeStatus_CHARGE_STATUS_SUCCEEDED)

	if bill.GetLineItemCount() != 2 {
		t.Errorf("line_item_count = %d, want 2", bill.GetLineItemCount())
	}

	if want := startTime.Add(time.Hour); !bill.GetClosedAt().AsTime().Equal(want) {
		t.Errorf("closed_at = %s, want %s", bill.GetClosedAt().AsTime(), want)
	}

	finalised := bt.lastFinaliseInput()
	if len(finalised.GetLineItemIds()) != 2 || finalised.GetBill().GetStatus() != feesv1.BillStatus_BILL_STATUS_CLOSED {
		t.Errorf("FinaliseBill got %d line items and status %s, want 2 and CLOSED",
			len(finalised.GetLineItemIds()), finalised.GetBill().GetStatus())
	}
}

func TestBillWorkflow_ClosesWhenThePeriodAndGraceHavePassed(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.allowStorageAndCharge()
	bt.updateAt(time.Minute, workflow.UpdateInitialise, "init")

	bill := bt.run()

	assertBillClosed(t, bill, feesv1.CloseReason_CLOSE_REASON_PERIOD_ENDED, feesv1.ChargeStatus_CHARGE_STATUS_SUCCEEDED)

	if want := periodEnd.Add(gracePeriod); !bill.GetClosedAt().AsTime().Equal(want) {
		t.Errorf("closed_at = %s, want %s", bill.GetClosedAt().AsTime(), want)
	}
}

func TestBillWorkflow_ClosesAtOnceWhenTheCloseTimeHasAlreadyPassed(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.allowStorageAndCharge()
	bt.input.GetBill().PeriodEndAt = timestamppb.New(startTime.Add(-48 * time.Hour))

	bill := bt.run()

	assertBillClosed(t, bill, feesv1.CloseReason_CLOSE_REASON_PERIOD_ENDED, feesv1.ChargeStatus_CHARGE_STATUS_SUCCEEDED)
	bt.env.AssertNumberOfCalls(t, "RecordBill", 1)
}

func TestBillWorkflow_InitialiseStoresTheBillOnce(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.allowStorageAndCharge()

	first := bt.updateAt(time.Minute, workflow.UpdateInitialise, "init-1")
	second := bt.updateAt(2*time.Minute, workflow.UpdateInitialise, "init-2")
	bt.signalCloseAt(time.Hour)

	bt.run()

	assertCompleted(t, first)
	assertCompleted(t, second)

	if resultOf[*workflowv1.InitialiseResult](t, second).GetCreated() {
		t.Error("second Initialise reported created = true, want false")
	}

	bt.env.AssertNumberOfCalls(t, "RecordBill", 1)
}

func TestBillWorkflow_RejectsInvalidLineItems(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		maxItems   int32
		totalMinor int64
		amount     *moneypb.Money
		wantType   string
	}{
		{
			name: "unsupported currency", amount: &moneypb.Money{CurrencyCode: "EUR", Units: 1},
			wantType: workflow.ErrorTypeInvalidLineItem,
		},
		{name: "zero amount", amount: &moneypb.Money{CurrencyCode: usd}, wantType: workflow.ErrorTypeInvalidLineItem},
		{
			name: "half a cent", amount: &moneypb.Money{CurrencyCode: usd, Nanos: 5_000_000},
			wantType: workflow.ErrorTypeInvalidLineItem,
		},
		{
			name: "total would overflow", totalMinor: math.MaxInt64, amount: &moneypb.Money{CurrencyCode: usd, Units: 1},
			wantType: workflow.ErrorTypeInvalidLineItem,
		},
		{
			name: "bill is full", maxItems: 1, amount: &moneypb.Money{CurrencyCode: usd, Units: 1},
			wantType: workflow.ErrorTypeTooManyLineItems,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			bt := newBillTest(t)
			bt.allowStorageAndCharge()
			bt.input.Recorded = true
			bt.input.GetBill().Total = usdAmount(t, tt.totalMinor)

			if tt.maxItems > 0 {
				bt.input.Limits = &workflowv1.Limits{MaxLineItems: tt.maxItems}
				bt.input.LineItems = []*feesv1.LineItem{lineItem(t, "earlier", "Earlier fee", 1)}
				bt.input.GetBill().LineItemCount = 1
			}

			outcome := bt.addAt(time.Minute, "new", feeText, tt.amount)
			bt.signalCloseAt(time.Hour)
			bt.run()

			assertRejected(t, outcome, tt.wantType)
			bt.env.AssertNotCalled(t, "RecordLineItem", mock.Anything, mock.Anything)
		})
	}
}

func TestBillWorkflow_RejectsLineItemsPastTheSizeLimit(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		maxBytes int64
		text     string
	}{
		// Each item counts 512 bytes of overhead plus its text, so two pass 1,000.
		{name: "bill is out of room", maxBytes: 1000, text: feeText},
		// 100 control characters are 100 bytes of text but up to 600 once escaped in JSON: 530 for the earlier item
		// plus 1,115 for this one passes 1,200, where the unescaped size (615) would fit.
		{name: "escaped text counts at its escaped size", maxBytes: 1200, text: strings.Repeat("\x01", 100)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			bt := newBillTest(t)
			bt.allowStorageAndCharge()
			bt.input.Recorded = true
			bt.input.Limits = &workflowv1.Limits{MaxLineItemsBytes: tt.maxBytes}
			bt.input.LineItems = []*feesv1.LineItem{lineItem(t, "earlier", "Earlier fee", 1)}
			bt.input.GetBill().LineItemCount = 1
			bt.input.GetBill().Total = usdAmount(t, 1)

			outcome := bt.addAt(time.Minute, "new", tt.text, &moneypb.Money{CurrencyCode: usd, Units: 1})
			bt.signalCloseAt(time.Hour)
			bt.run()

			assertRejected(t, outcome, workflow.ErrorTypeTooManyLineItems)
			bt.env.AssertNotCalled(t, "RecordLineItem", mock.Anything, mock.Anything)
		})
	}
}

func TestBillWorkflow_RejectsLineItemsBeforeTheBillIsStored(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.allowStorageAndCharge()

	outcome := bt.addAt(time.Minute, "fee-1", "Wire fee", usdAmount(t, 100))
	bt.signalCloseAt(time.Hour)
	bt.run()

	assertRejected(t, outcome, workflow.ErrorTypeBillNotReady)
}

func TestBillWorkflow_RejectsLineItemsBeforeThePeriodStarts(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.allowStorageAndCharge()
	bt.input.Recorded = true
	bt.input.GetBill().PeriodStartAt = timestamppb.New(startTime.Add(time.Hour))

	early := bt.addAt(time.Minute, "fee-1", "Wire fee", usdAmount(t, 100))
	onTime := bt.addAt(time.Hour, "fee-1", "Wire fee", usdAmount(t, 100))
	bt.signalCloseAt(2 * time.Hour)

	bill := bt.run()

	assertRejected(t, early, workflow.ErrorTypePeriodNotStarted)
	assertCompleted(t, onTime)
	assertTotal(t, bill.GetTotal(), 100)
}

func TestBillWorkflow_RejectsLineItemsOnceClosing(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.allowStorage()
	bt.env.OnActivity(bt.activities.ChargeBill, mock.Anything, mock.Anything).After(time.Hour).Return(nil)
	bt.input.Recorded = true

	bt.signalCloseAt(time.Minute)
	outcome := bt.addAt(10*time.Minute, "late-fee", "Late fee", usdAmount(t, 100))

	bill := bt.run()

	assertRejected(t, outcome, workflow.ErrorTypeBillClosed)

	if bill.GetLineItemCount() != 0 {
		t.Errorf("line_item_count = %d, want 0", bill.GetLineItemCount())
	}
}

func TestBillWorkflow_RepeatedKeyReturnsTheOriginalLineItem(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.allowStorageAndCharge()
	bt.input.Recorded = true

	first := bt.addAt(time.Minute, "fee-1", "Wire fee", usdAmount(t, 1500))
	retry := bt.addAt(2*time.Minute, "fee-1", "Wire fee", usdAmount(t, 1500))
	bt.signalCloseAt(time.Hour)

	bill := bt.run()

	assertCompleted(t, first)
	assertCompleted(t, retry)

	original := resultOf[*feesv1.AddLineItemResponse](t, first).GetLineItem()
	if repeated := resultOf[*feesv1.AddLineItemResponse](t, retry).GetLineItem(); repeated.GetId() != original.GetId() {
		t.Errorf("retry returned line item %s, want the original %s", repeated.GetId(), original.GetId())
	}

	assertTotal(t, bill.GetTotal(), 1500)
	bt.env.AssertNumberOfCalls(t, "RecordLineItem", 1)
}

func TestBillWorkflow_RejectsAKeyReusedForADifferentLineItem(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.allowStorageAndCharge()
	bt.input.Recorded = true

	bt.addAt(time.Minute, "fee-1", "Wire fee", usdAmount(t, 1500))
	reused := bt.addAt(2*time.Minute, "fee-1", "Wire fee", usdAmount(t, 9999))
	bt.signalCloseAt(time.Hour)

	bill := bt.run()

	assertRejected(t, reused, workflow.ErrorTypeIdempotencyKeyReused)
	assertTotal(t, bill.GetTotal(), 1500)
}

func TestBillWorkflow_FailedStorageLeavesTheBillUnchanged(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.input.Recorded = true
	// Registered first, so its three failures (one call and two retries) come before the success allowStorage adds.
	bt.env.OnActivity(bt.activities.RecordLineItem, mock.Anything, mock.Anything).Return(errDatabase).Times(3)
	bt.allowStorageAndCharge()

	failed := bt.addAt(time.Minute, "fee-1", "Wire fee", usdAmount(t, 1500))
	retried := bt.addAt(time.Hour, "fee-1", "Wire fee", usdAmount(t, 1500))
	bt.signalCloseAt(2 * time.Hour)

	bill := bt.run()

	if !failed.done || !hasErrorType(failed.err, workflow.ErrorTypeStorageUnavailable) {
		t.Fatalf("first add = %+v, want it to fail with %s", failed, workflow.ErrorTypeStorageUnavailable)
	}

	assertCompleted(t, retried)
	assertTotal(t, bill.GetTotal(), 1500)

	if bill.GetLineItemCount() != 1 {
		t.Errorf("line_item_count = %d, want 1", bill.GetLineItemCount())
	}
}

func TestBillWorkflow_ConvertsAFeeInAnotherCurrency(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.allowStorageAndCharge()
	bt.input.Recorded = true

	gel := &moneypb.Money{CurrencyCode: gel, Units: 10}
	converted := &workflowv1.ConvertAmountResult{
		Amount: usdAmount(t, 385), ExchangeRate: rateGELToUSD, ExchangeRateAt: timestamppb.New(rateTime),
	}
	bt.env.OnActivity(bt.activities.ConvertAmount, mock.Anything,
		&workflowv1.ConvertAmountInput{Amount: gel, CurrencyCode: usd}).Return(converted, nil).Once()

	inGEL := bt.addAt(time.Minute, "fee-1", "Georgian wire fee", gel)
	inUSD := bt.addAt(2*time.Minute, "fee-2", "Wire fee", usdAmount(t, 1500))
	bt.signalCloseAt(time.Hour)

	bill := bt.run()

	assertCompleted(t, inGEL)
	assertCompleted(t, inUSD)
	assertTotal(t, bill.GetTotal(), 1885)
	bt.env.AssertNumberOfCalls(t, "ConvertAmount", 1)

	wantGEL := &feesv1.LineItem{
		Amount: usdAmount(t, 385), OriginalAmount: gel, ExchangeRate: rateGELToUSD, ExchangeRateAt: timestamppb.New(rateTime),
	}
	wantUSD := &feesv1.LineItem{Amount: usdAmount(t, 1500), OriginalAmount: usdAmount(t, 1500), ExchangeRate: "1"}

	for item, want := range map[*feesv1.LineItem]*feesv1.LineItem{
		resultOf[*feesv1.AddLineItemResponse](t, inGEL).GetLineItem(): wantGEL,
		resultOf[*feesv1.AddLineItemResponse](t, inUSD).GetLineItem(): wantUSD,
	} {
		got := &feesv1.LineItem{
			Amount: item.GetAmount(), OriginalAmount: item.GetOriginalAmount(), ExchangeRate: item.GetExchangeRate(),
			ExchangeRateAt: item.GetExchangeRateAt(),
		}
		if !proto.Equal(got, want) {
			t.Errorf("line item %s conversion = %v, want %v", item.GetIdempotencyKey(), got, want)
		}
	}
}

func TestBillWorkflow_RetryOfAConvertedFeeNeedsNoRate(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.allowStorageAndCharge()
	bt.input.Recorded = true

	gel := &moneypb.Money{CurrencyCode: gel, Units: 10}
	converted := &workflowv1.ConvertAmountResult{Amount: usdAmount(t, 385), ExchangeRate: rateGELToUSD}
	bt.env.OnActivity(bt.activities.ConvertAmount, mock.Anything, mock.Anything).Return(converted, nil).Once()

	first := bt.addAt(time.Minute, "fee-1", "Georgian wire fee", gel)
	retried := bt.addAt(2*time.Minute, "fee-1", "Georgian wire fee", gel)
	bt.signalCloseAt(time.Hour)

	bill := bt.run()

	assertCompleted(t, first)
	assertCompleted(t, retried)
	assertTotal(t, bill.GetTotal(), 385)
	bt.env.AssertNumberOfCalls(t, "ConvertAmount", 1)

	if a, b := resultOf[*feesv1.AddLineItemResponse](t, first).GetLineItem(),
		resultOf[*feesv1.AddLineItemResponse](t, retried).GetLineItem(); !proto.Equal(a, b) {
		t.Errorf("retry returned %v, want the original %v", b, a)
	}
}

func TestBillWorkflow_FailedConversionLeavesTheBillUnchanged(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		err      error
		wantType string
	}{
		{name: "rates unavailable", err: errors.New("provider down"), wantType: workflow.ErrorTypeExchangeRateUnavailable},
		{
			name:     "fee cannot be converted",
			err:      temporal.NewNonRetryableApplicationError("no rate", workflow.ErrorTypeInvalidLineItem, nil),
			wantType: workflow.ErrorTypeInvalidLineItem,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			bt := newBillTest(t)
			bt.allowStorageAndCharge()
			bt.input.Recorded = true
			bt.env.OnActivity(bt.activities.ConvertAmount, mock.Anything, mock.Anything).Return(nil, tt.err)

			failed := bt.addAt(time.Minute, "fee-1", "Georgian wire fee", &moneypb.Money{CurrencyCode: gel, Units: 10})
			bt.signalCloseAt(time.Hour)

			bill := bt.run()

			if !failed.done || !hasErrorType(failed.err, tt.wantType) {
				t.Fatalf("add = %+v, want it to fail with %s", failed, tt.wantType)
			}

			assertTotal(t, bill.GetTotal(), 0)
			bt.env.AssertNotCalled(t, "RecordLineItem", mock.Anything, mock.Anything)
		})
	}
}

func TestBillWorkflow_MarksADeclinedChargeFailed(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.allowStorage()
	bt.input.Recorded = true

	declined := temporal.NewNonRetryableApplicationError("declined", workflow.ErrorTypePaymentDeclined, nil)
	bt.env.OnActivity(bt.activities.ChargeBill, mock.Anything, mock.Anything).Return(declined)
	bt.signalCloseAt(time.Minute)

	bill := bt.run()

	assertBillClosed(t, bill, feesv1.CloseReason_CLOSE_REASON_REQUESTED, feesv1.ChargeStatus_CHARGE_STATUS_FAILED)
	bt.env.AssertNumberOfCalls(t, "ChargeBill", 1)
}

func TestBillWorkflow_GivesUpOnTheChargeAfterTheRetryWindow(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.allowStorage()
	bt.input.Recorded = true
	bt.input.Limits = &workflowv1.Limits{ChargeRetryWindow: durationpb.New(30 * time.Second)}
	bt.env.OnActivity(bt.activities.ChargeBill, mock.Anything, mock.Anything).Return(errors.New("provider down"))
	bt.signalCloseAt(time.Minute)

	bill := bt.run()

	assertBillClosed(t, bill, feesv1.CloseReason_CLOSE_REASON_REQUESTED, feesv1.ChargeStatus_CHARGE_STATUS_FAILED)

	if elapsed := bill.GetChargeCompletedAt().AsTime().Sub(bill.GetClosedAt().AsTime()); elapsed > time.Minute {
		t.Errorf("charge gave up %s after closing, want within the 30s window", elapsed)
	}
}

func TestBillWorkflow_ResumesStateCarriedByContinueAsNew(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.allowStorageAndCharge()
	bt.input.Recorded = true
	bt.input.LineItems = []*feesv1.LineItem{lineItem(t, "fee-1", "Wire fee", 1500)}
	bt.input.GetBill().Total = usdAmount(t, 1500)
	bt.input.GetBill().LineItemCount = 1

	retry := bt.addAt(time.Minute, "fee-1", "Wire fee", usdAmount(t, 1500))
	next := bt.addAt(2*time.Minute, "fee-2", "FX markup", usdAmount(t, 250))
	bt.signalCloseAt(time.Hour)

	bill := bt.run()

	assertCompleted(t, retry)
	assertCompleted(t, next)
	assertTotal(t, bill.GetTotal(), 1750)

	ids := bt.lastFinaliseInput().GetLineItemIds()
	if len(ids) != 2 || ids[0] != bt.input.GetLineItems()[0].GetId() {
		t.Errorf("FinaliseBill line items = %v, want the carried item first, then the new one", ids)
	}

	bt.env.AssertNumberOfCalls(t, "RecordLineItem", 1)
}

func TestBillWorkflow_ContinuesAsNewWithItsStateWhenSuggested(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.allowStorageAndCharge()
	bt.input.Recorded = true

	bt.addAt(time.Minute, "fee-1", "Wire fee", usdAmount(t, 1500))
	bt.env.RegisterDelayedCallback(func() { bt.env.SetContinueAsNewSuggested(true) }, 2*time.Minute)

	bt.env.ExecuteWorkflow(workflow.BillWorkflow, bt.input)

	var continued *sdkworkflow.ContinueAsNewError
	if err := bt.env.GetWorkflowError(); !errors.As(err, &continued) {
		t.Fatalf("workflow error = %v, want continue-as-new", err)
	}

	var next workflowv1.BillWorkflowInput
	if err := converter.GetDefaultDataConverter().FromPayloads(continued.Input, &next); err != nil {
		t.Fatalf("decoding the next run's input: %v", err)
	}

	items := next.GetLineItems()
	if !next.GetRecorded() || len(items) != 1 || items[0].GetIdempotencyKey() != "fee-1" {
		t.Errorf("next run's input = recorded %t with %d line items, want recorded with fee-1",
			next.GetRecorded(), len(items))
	}

	assertTotal(t, next.GetBill().GetTotal(), 1500)

	if next.GetLimits().GetMaxLineItems() != workflow.DefaultMaxLineItems {
		t.Errorf("next run's max_line_items = %d, want the default %d", next.GetLimits().GetMaxLineItems(),
			workflow.DefaultMaxLineItems)
	}
}

func TestBillWorkflow_QueryReturnsTheBill(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.allowStorageAndCharge()
	bt.input.Recorded = true
	bt.addAt(time.Minute, "fee-1", "Wire fee", usdAmount(t, 1500))

	var queried feesv1.Bill

	bt.env.RegisterDelayedCallback(func() {
		encoded, err := bt.env.QueryWorkflow(workflow.QueryBill)
		if err != nil {
			t.Errorf("QueryWorkflow: %v", err)

			return
		}

		if err := encoded.Get(&queried); err != nil {
			t.Errorf("decoding query result: %v", err)
		}
	}, 2*time.Minute)
	bt.signalCloseAt(time.Hour)

	bt.run()

	if queried.GetStatus() != feesv1.BillStatus_BILL_STATUS_OPEN || queried.GetLineItemCount() != 1 {
		t.Errorf("queried bill = %s with %d line items, want OPEN with 1", queried.GetStatus(), queried.GetLineItemCount())
	}

	assertTotal(t, queried.GetTotal(), 1500)
}

func newBillTest(t *testing.T) *billTest {
	t.Helper()

	var suite testsuite.WorkflowTestSuite

	env := suite.NewTestWorkflowEnvironment()
	env.SetStartTime(startTime)

	activities := workflow.NewActivities(nil, nil, nil)
	env.RegisterActivity(activities)

	return &billTest{
		t:          t,
		env:        env,
		activities: activities,
		input:      &workflowv1.BillWorkflowInput{Bill: newBill(t)},
	}
}

// newBill returns an open USD bill for December 2026 with nothing on it yet.
func newBill(t *testing.T) *feesv1.Bill {
	t.Helper()

	return &feesv1.Bill{
		Id:               workflow.BillID(customerID, startTime),
		CustomerId:       customerID,
		CurrencyCode:     usd,
		Status:           feesv1.BillStatus_BILL_STATUS_OPEN,
		PeriodStartAt:    timestamppb.New(startTime),
		PeriodEndAt:      timestamppb.New(periodEnd),
		CloseGracePeriod: durationpb.New(gracePeriod),
		Total:            usdAmount(t, 0),
		CreatedAt:        timestamppb.New(startTime),
	}
}

// allowStorage lets every storage activity succeed, remembering what FinaliseBill was given.
func (bt *billTest) allowStorage() {
	bt.env.OnActivity(bt.activities.RecordBill, mock.Anything, mock.Anything).Return(nil)
	bt.env.OnActivity(bt.activities.RecordLineItem, mock.Anything, mock.Anything).Return(nil)
	bt.env.OnActivity(bt.activities.FinaliseBill, mock.Anything, mock.Anything).Return(
		func(_ context.Context, input *workflowv1.FinaliseBillInput) error {
			bt.finalised = input

			return nil
		})
	bt.env.OnActivity(bt.activities.RecordBillCharge, mock.Anything, mock.Anything).Return(nil)
}

// allowStorageAndCharge lets every activity succeed.
func (bt *billTest) allowStorageAndCharge() {
	bt.allowStorage()
	bt.env.OnActivity(bt.activities.ChargeBill, mock.Anything, mock.Anything).Return(nil)
}

// updateAt sends an Update after delay and returns where its outcome will be recorded.
func (bt *billTest) updateAt(delay time.Duration, name, updateID string, args ...any) *updateOutcome {
	outcome := &updateOutcome{}

	bt.env.RegisterDelayedCallback(func() {
		bt.env.UpdateWorkflow(name, updateID, &testsuite.TestUpdateCallback{
			OnAccept: func() {},
			OnReject: func(err error) { outcome.rejected = err },
			OnComplete: func(result any, err error) {
				outcome.result, outcome.err, outcome.done = result, err, true
			},
		}, args...)
	}, delay)

	return outcome
}

// addAt sends an AddLineItem Update after delay.
func (bt *billTest) addAt(delay time.Duration, key, description string, amount *moneypb.Money) *updateOutcome {
	request := &feesv1.AddLineItemRequest{
		BillId:         bt.input.GetBill().GetId(),
		IdempotencyKey: key,
		Description:    description,
		Amount:         amount,
	}

	return bt.updateAt(delay, workflow.UpdateAddLineItem, key+"@"+delay.String(), request)
}

// signalCloseAt sends the Close signal after delay.
func (bt *billTest) signalCloseAt(delay time.Duration) {
	bt.env.RegisterDelayedCallback(func() { bt.env.SignalWorkflow(workflow.SignalClose, nil) }, delay)
}

// run executes the workflow to completion and returns the final bill.
func (bt *billTest) run() *feesv1.Bill {
	bt.t.Helper()

	bt.env.ExecuteWorkflow(workflow.BillWorkflow, bt.input)

	if !bt.env.IsWorkflowCompleted() {
		bt.t.Fatal("workflow did not complete")
	}

	if err := bt.env.GetWorkflowError(); err != nil {
		bt.t.Fatalf("workflow failed: %v", err)
	}

	var bill feesv1.Bill
	if err := bt.env.GetWorkflowResult(&bill); err != nil {
		bt.t.Fatalf("decoding workflow result: %v", err)
	}

	return &bill
}

// lastFinaliseInput returns what the workflow passed to FinaliseBill.
func (bt *billTest) lastFinaliseInput() *workflowv1.FinaliseBillInput {
	bt.t.Helper()

	if bt.finalised == nil {
		bt.t.Fatal("FinaliseBill was not called")
	}

	return bt.finalised
}

func usdAmount(t *testing.T, minorUnits int64) *moneypb.Money {
	t.Helper()

	amount, err := money.FromMinorUnits(minorUnits, usd)
	if err != nil {
		t.Fatalf("FromMinorUnits: %v", err)
	}

	return amount
}

func lineItem(t *testing.T, key, description string, minorUnits int64) *feesv1.LineItem {
	t.Helper()

	return &feesv1.LineItem{
		Id:             uuid.Must(uuid.NewV7()).String(),
		BillId:         workflow.BillID(customerID, startTime),
		IdempotencyKey: key,
		Description:    description,
		Amount:         usdAmount(t, minorUnits),
		CreatedAt:      timestamppb.New(startTime),
	}
}

// resultOf returns an Update's result as T, failing the test if it holds something else.
func resultOf[T any](t *testing.T, outcome *updateOutcome) T {
	t.Helper()

	result, ok := outcome.result.(T)
	if !ok {
		t.Fatalf("update result = %T, want %T", outcome.result, result)
	}

	return result
}

func assertCompleted(t *testing.T, outcome *updateOutcome) {
	t.Helper()

	if outcome.rejected != nil || !outcome.done || outcome.err != nil {
		t.Fatalf("update = %+v, want it accepted and completed without error", outcome)
	}
}

func assertRejected(t *testing.T, outcome *updateOutcome, wantType string) {
	t.Helper()

	if !hasErrorType(outcome.rejected, wantType) {
		t.Errorf("update rejection = %v, want error type %s", outcome.rejected, wantType)
	}
}

func assertBillClosed(t *testing.T, bill *feesv1.Bill, reason feesv1.CloseReason, charge feesv1.ChargeStatus) {
	t.Helper()

	closedAsExpected := bill.GetStatus() == feesv1.BillStatus_BILL_STATUS_CLOSED && bill.GetCloseReason() == reason &&
		bill.GetChargeStatus() == charge
	if !closedAsExpected {
		t.Errorf("bill = %s/%s/%s, want CLOSED/%s/%s",
			bill.GetStatus(), bill.GetCloseReason(), bill.GetChargeStatus(), reason, charge)
	}

	if bill.GetChargeCompletedAt() == nil {
		t.Error("charge_completed_at is unset")
	}
}

func assertTotal(t *testing.T, got *moneypb.Money, wantMinorUnits int64) {
	t.Helper()

	minorUnits, err := money.MinorUnits(got)
	if err != nil || minorUnits != wantMinorUnits || got.GetCurrencyCode() != usd {
		t.Errorf("total = %v (%d minor units, %v), want %d USD minor units", got, minorUnits, err, wantMinorUnits)
	}
}

func hasErrorType(err error, wantType string) bool {
	var appErr *temporal.ApplicationError

	return errors.As(err, &appErr) && appErr.Type() == wantType
}
