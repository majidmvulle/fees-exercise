package workflow_test

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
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
	// firstFee is the idempotency key of a bill's first line item.
	firstFee = "fee-1"
	usd      = "USD"
	gel      = "GEL"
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
	stored     *workflowv1.StoreBillInput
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

	stored := bt.storedInput()
	if len(stored.GetLineItems()) != 2 || !proto.Equal(stored.GetBill(), bill) {
		t.Errorf("StoreBill got %d line items and bill %v, want 2 and the finished bill %v",
			len(stored.GetLineItems()), stored.GetBill(), bill)
	}

	for i, key := range []string{firstFee, "fee-2"} {
		if got := stored.GetLineItems()[i].GetIdempotencyKey(); got != key {
			t.Errorf("stored line item %d = %s, want %s", i, got, key)
		}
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
	bt.env.AssertNumberOfCalls(t, "StoreBill", 1)
}

func TestBillWorkflow_OnlyTheFirstInitialiseCreates(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.allowStorageAndCharge()

	first := bt.updateAt(time.Minute, workflow.UpdateInitialise, "init-1")
	second := bt.updateAt(2*time.Minute, workflow.UpdateInitialise, "init-2")
	bt.signalCloseAt(time.Hour)

	bt.run()

	assertCompleted(t, first)
	assertCompleted(t, second)

	if !resultOf[*workflowv1.InitialiseResult](t, first).GetCreated() {
		t.Error("first Initialise reported created = false, want true")
	}

	if resultOf[*workflowv1.InitialiseResult](t, second).GetCreated() {
		t.Error("second Initialise reported created = true, want false")
	}

	// Nothing is stored while the bill is open: the only storage is the finished bill.
	bt.env.AssertNumberOfCalls(t, "StoreBill", 1)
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
			bt.input.GetBill().Total = usdAmount(t, tt.totalMinor)

			if tt.maxItems > 0 {
				bt.input.Limits = &workflowv1.Limits{MaxLineItems: tt.maxItems}
				bt.addAt(time.Second, "earlier", "Earlier fee", usdAmount(t, 1))
			}

			outcome := bt.addAt(time.Minute, "new", feeText, tt.amount)
			bt.signalCloseAt(time.Hour)
			bt.run()

			assertRejected(t, outcome, tt.wantType)
			assertNotStored(t, bt.storedInput(), "new")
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
			bt.input.Limits = &workflowv1.Limits{MaxLineItemsBytes: tt.maxBytes}
			bt.addAt(time.Second, "earlier", "Earlier fee", usdAmount(t, 1))

			outcome := bt.addAt(time.Minute, "new", tt.text, &moneypb.Money{CurrencyCode: usd, Units: 1})
			bt.signalCloseAt(time.Hour)
			bt.run()

			assertRejected(t, outcome, workflow.ErrorTypeTooManyLineItems)
			assertNotStored(t, bt.storedInput(), "new")
		})
	}
}

func TestBillWorkflow_RejectsLineItemsBeforeThePeriodStarts(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.allowStorageAndCharge()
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

	bt.addAt(time.Second, firstFee, feeText, usdAmount(t, 100))
	bt.signalCloseAt(time.Minute)
	outcome := bt.addAt(10*time.Minute, "late-fee", "Late fee", usdAmount(t, 100))

	bill := bt.run()

	assertRejected(t, outcome, workflow.ErrorTypeBillClosed)

	if bill.GetLineItemCount() != 1 {
		t.Errorf("line_item_count = %d, want 1", bill.GetLineItemCount())
	}
}

func TestBillWorkflow_RepeatedKeyReturnsTheOriginalLineItem(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.allowStorageAndCharge()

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

	if stored := bt.storedInput().GetLineItems(); len(stored) != 1 {
		t.Errorf("stored %d line items, want 1", len(stored))
	}
}

func TestBillWorkflow_RejectsAKeyReusedForADifferentLineItem(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.allowStorageAndCharge()

	bt.addAt(time.Minute, "fee-1", "Wire fee", usdAmount(t, 1500))
	reused := bt.addAt(2*time.Minute, "fee-1", "Wire fee", usdAmount(t, 9999))
	bt.signalCloseAt(time.Hour)

	bill := bt.run()

	assertRejected(t, reused, workflow.ErrorTypeIdempotencyKeyReused)
	assertTotal(t, bill.GetTotal(), 1500)
}

func TestBillWorkflow_RetriesStoringTheFinishedBillUntilItSucceeds(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	// Registered first, so its failures come before the success allowStorage adds.
	bt.env.OnActivity(bt.activities.StoreBill, mock.Anything, mock.Anything).Return(errDatabase).Times(5)
	bt.allowStorageAndCharge()

	bt.addAt(time.Minute, "fee-1", "Wire fee", usdAmount(t, 1500))
	bt.signalCloseAt(time.Hour)

	bill := bt.run()

	assertBillClosed(t, bill, feesv1.CloseReason_CLOSE_REASON_REQUESTED, feesv1.ChargeStatus_CHARGE_STATUS_SUCCEEDED)
	bt.env.AssertNumberOfCalls(t, "StoreBill", 6)

	if stored := bt.storedInput().GetLineItems(); len(stored) != 1 {
		t.Errorf("stored %d line items, want 1", len(stored))
	}
}

func TestBillWorkflow_ConvertsAFeeInAnotherCurrency(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.allowStorageAndCharge()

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
			bt.env.OnActivity(bt.activities.ConvertAmount, mock.Anything, mock.Anything).Return(nil, tt.err)

			failed := bt.addAt(time.Minute, "fee-1", "Georgian wire fee", &moneypb.Money{CurrencyCode: gel, Units: 10})
			bt.signalCloseAt(time.Hour)

			bill := bt.run()

			if !failed.done || !hasErrorType(failed.err, tt.wantType) {
				t.Fatalf("add = %+v, want it to fail with %s", failed, tt.wantType)
			}

			assertTotal(t, bill.GetTotal(), 0)
			assertNotStored(t, bt.storedInput(), "fee-1")
		})
	}
}

func TestBillWorkflow_MarksADeclinedChargeFailed(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.allowStorage()

	declined := temporal.NewNonRetryableApplicationError("declined", workflow.ErrorTypePaymentDeclined, nil)
	bt.env.OnActivity(bt.activities.ChargeBill, mock.Anything, mock.Anything).Return(declined)
	bt.addAt(time.Second, firstFee, feeText, usdAmount(t, 100))
	bt.signalCloseAt(time.Minute)

	bill := bt.run()

	assertBillClosed(t, bill, feesv1.CloseReason_CLOSE_REASON_REQUESTED, feesv1.ChargeStatus_CHARGE_STATUS_FAILED)
	bt.env.AssertNumberOfCalls(t, "ChargeBill", 1)
}

func TestBillWorkflow_DoesNotChargeAZeroTotal(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.allowStorageAndCharge()
	bt.signalCloseAt(time.Minute)

	bill := bt.run()

	assertTotal(t, bill.GetTotal(), 0)
	assertBillClosed(t, bill, feesv1.CloseReason_CLOSE_REASON_REQUESTED, feesv1.ChargeStatus_CHARGE_STATUS_SUCCEEDED)
	bt.env.AssertActivityNumberOfCalls(t, "ChargeBill", 0)
	bt.env.AssertNumberOfCalls(t, "StoreBill", 1)
}

func TestBillWorkflow_RetriesTheChargeUntilTheProviderAnswers(t *testing.T) {
	t.Parallel()

	// Failures that leave the outcome unknown, such as a provider that times out, are retried for as long as they
	// last: marking the bill FAILED could record a charge that went through. Eight slow failures take several
	// minutes, past the two-minute window the charge used to give up after; the test environment stops any retry at
	// ten attempts.
	const failures = 8

	bt := newBillTest(t)
	bt.allowStorage()
	bt.env.OnActivity(bt.activities.ChargeBill, mock.Anything, mock.Anything).
		After(9 * time.Second).Return(errors.New("provider timed out")).Times(failures)
	bt.env.OnActivity(bt.activities.ChargeBill, mock.Anything, mock.Anything).Return(nil).Once()
	bt.addAt(time.Second, firstFee, feeText, usdAmount(t, 100))
	bt.signalCloseAt(time.Minute)

	bill := bt.run()

	assertBillClosed(t, bill, feesv1.CloseReason_CLOSE_REASON_REQUESTED, feesv1.ChargeStatus_CHARGE_STATUS_SUCCEEDED)
	bt.env.AssertNumberOfCalls(t, "ChargeBill", failures+1)

	if elapsed := bill.GetChargeCompletedAt().AsTime().Sub(bill.GetClosedAt().AsTime()); elapsed < 2*time.Minute {
		t.Errorf("charge succeeded %s after closing, want it retried past 2 minutes", elapsed)
	}
}

func TestBillWorkflow_ACloseSignalIsNeverLost(t *testing.T) {
	t.Parallel()

	// A Close signal arriving as Temporal suggests continuing as new is handled: the workflow never continues as new,
	// so the suggestion changes nothing.
	bt := newBillTest(t)
	bt.allowStorageAndCharge()

	bt.addAt(time.Minute, "fee-1", "Wire fee", usdAmount(t, 1500))
	bt.env.RegisterDelayedCallback(func() {
		bt.env.SetContinueAsNewSuggested(true)
		bt.env.SignalWorkflow(workflow.SignalClose, nil)
	}, time.Hour)

	bill := bt.run()

	assertBillClosed(t, bill, feesv1.CloseReason_CLOSE_REASON_REQUESTED, feesv1.ChargeStatus_CHARGE_STATUS_SUCCEEDED)

	if want := startTime.Add(time.Hour); !bill.GetClosedAt().AsTime().Equal(want) {
		t.Errorf("closed_at = %s, want %s, when the signal arrived", bill.GetClosedAt().AsTime(), want)
	}
}

func TestBillWorkflow_ACloseDuringAnInFlightAddWaitsForIt(t *testing.T) {
	t.Parallel()

	// The add was accepted before the close, so it is billed; an add sent after the close is refused.
	bt := newBillTest(t)
	bt.allowStorageAndCharge()
	bt.convertSlowly(10 * time.Minute)

	inFlight := bt.addAt(time.Minute, "fee-1", "Georgian wire fee", gelAmount(10))
	bt.signalCloseAt(5 * time.Minute)
	late := bt.addAt(7*time.Minute, "fee-2", "Wire fee", usdAmount(t, 1500))

	bill := bt.run()

	assertCompleted(t, inFlight)
	assertRejected(t, late, workflow.ErrorTypeBillClosed)
	assertBillClosed(t, bill, feesv1.CloseReason_CLOSE_REASON_REQUESTED, feesv1.ChargeStatus_CHARGE_STATUS_SUCCEEDED)
	assertTotal(t, bill.GetTotal(), 385)

	if want := startTime.Add(11 * time.Minute); !bill.GetClosedAt().AsTime().Equal(want) {
		t.Errorf("closed_at = %s, want %s, when the in-flight add finished", bill.GetClosedAt().AsTime(), want)
	}

	if stored := bt.storedInput().GetLineItems(); len(stored) != 1 || stored[0].GetIdempotencyKey() != "fee-1" {
		t.Errorf("stored line items = %v, want only fee-1", stored)
	}
}

func TestBillWorkflow_OverlappingAddsWithTheSameKeyAddOneLineItem(t *testing.T) {
	t.Parallel()

	first, second := runOverlappingAddsWithOneKey(t, gelAmount(10))

	assertCompleted(t, second)

	if a, b := resultOf[*feesv1.AddLineItemResponse](t, first).GetLineItem(),
		resultOf[*feesv1.AddLineItemResponse](t, second).GetLineItem(); !proto.Equal(a, b) {
		t.Errorf("second add returned %v, want the first's %v", b, a)
	}
}

func TestBillWorkflow_OverlappingAddsReusingAKeyForADifferentAmount(t *testing.T) {
	t.Parallel()

	_, second := runOverlappingAddsWithOneKey(t, gelAmount(20))

	if !second.done || !hasErrorType(second.err, workflow.ErrorTypeIdempotencyKeyReused) {
		t.Errorf("second add = %+v, want it to fail with %s", second, workflow.ErrorTypeIdempotencyKeyReused)
	}
}

func TestBillWorkflow_OverlappingAddsAtTheLineItemLimit(t *testing.T) {
	t.Parallel()

	// Both pass the validator on an empty bill; only the first to finish converting fits.
	bt := newBillTest(t)
	bt.allowStorageAndCharge()
	bt.input.Limits = &workflowv1.Limits{MaxLineItems: 1}
	bt.convertSlowly(10 * time.Minute)

	first := bt.addAt(time.Minute, "fee-1", "Georgian wire fee", gelAmount(10))
	second := bt.addAt(2*time.Minute, "fee-2", "Georgian wire fee", gelAmount(10))
	bt.signalCloseAt(time.Hour)

	bill := bt.run()

	assertCompleted(t, first)

	if !second.done || !hasErrorType(second.err, workflow.ErrorTypeTooManyLineItems) {
		t.Errorf("second add = %+v, want it to fail with %s", second, workflow.ErrorTypeTooManyLineItems)
	}

	if bill.GetLineItemCount() != 1 {
		t.Errorf("line_item_count = %d, want 1", bill.GetLineItemCount())
	}

	assertTotal(t, bill.GetTotal(), 385)
	assertNotStored(t, bt.storedInput(), "fee-2")
}

func TestBillWorkflow_QueryReturnsTheBill(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.allowStorageAndCharge()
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

func TestBillWorkflow_QueryPagesTheLineItems(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.allowStorageAndCharge()

	keys := []string{"page-fee-1", "page-fee-2", "page-fee-3"}
	for i, key := range keys {
		bt.addAt(time.Duration(i+1)*time.Minute, key, "Wire fee", usdAmount(t, 100))
	}

	var pages []*workflowv1.LineItemsPage

	bt.env.RegisterDelayedCallback(func() { pages = bt.queryLineItemPages(2, 2) }, time.Hour)
	bt.signalCloseAt(2 * time.Hour)

	bt.run()

	if len(pages) != 2 || !pages[0].GetMore() || pages[1].GetMore() {
		t.Fatalf("pages = %v, want two, the first saying more follow", pages)
	}

	var listed []string

	for _, page := range pages {
		for _, item := range page.GetLineItems() {
			listed = append(listed, item.GetIdempotencyKey())
		}
	}

	if !slices.Equal(listed, keys) {
		t.Errorf("listed %v, want %v in the order they were added", listed, keys)
	}
}

func newBillTest(t *testing.T) *billTest {
	t.Helper()

	var suite testsuite.WorkflowTestSuite

	env := suite.NewTestWorkflowEnvironment()
	env.SetStartTime(startTime)
	env.SetDataConverter(workflow.DataConverter())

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

// allowStorage lets StoreBill succeed, remembering what it was given.
func (bt *billTest) allowStorage() {
	bt.env.OnActivity(bt.activities.StoreBill, mock.Anything, mock.Anything).Return(
		func(_ context.Context, input *workflowv1.StoreBillInput) error {
			bt.stored = input

			return nil
		})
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

// runOverlappingAddsWithOneKey sends GEL 10 and then secondAmount under one key while the first is converting, and
// checks that only the first was billed. Both pass the validator, as neither is on the bill yet, so both convert.
func runOverlappingAddsWithOneKey(t *testing.T, secondAmount *moneypb.Money) (first, second *updateOutcome) {
	t.Helper()

	bt := newBillTest(t)
	bt.allowStorageAndCharge()
	bt.convertSlowly(10 * time.Minute)

	first = bt.addAt(time.Minute, "fee-1", "Georgian wire fee", gelAmount(10))
	second = bt.addAt(2*time.Minute, "fee-1", "Georgian wire fee", secondAmount)
	bt.signalCloseAt(time.Hour)

	bill := bt.run()

	assertCompleted(t, first)
	assertTotal(t, bill.GetTotal(), 385)
	bt.env.AssertNumberOfCalls(t, "ConvertAmount", 2)

	if stored := bt.storedInput().GetLineItems(); len(stored) != 1 {
		t.Errorf("stored %d line items, want 1", len(stored))
	}

	return first, second
}

// convertSlowly makes every conversion return GEL 10's value in USD after delay, so adds sent meanwhile overlap it.
func (bt *billTest) convertSlowly(delay time.Duration) {
	converted := &workflowv1.ConvertAmountResult{Amount: usdAmount(bt.t, 385), ExchangeRate: rateGELToUSD}
	bt.env.OnActivity(bt.activities.ConvertAmount, mock.Anything, mock.Anything).After(delay).Return(converted, nil)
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

// queryLineItemPages queries the running workflow for count pages of line items of pageSize each, following each
// page from the last item of the one before.
func (bt *billTest) queryLineItemPages(count int, pageSize int32) []*workflowv1.LineItemsPage {
	bt.t.Helper()

	pages := make([]*workflowv1.LineItemsPage, 0, count)
	query := &workflowv1.LineItemsQuery{PageSize: pageSize}

	for range count {
		encoded, err := bt.env.QueryWorkflow(workflow.QueryLineItems, query)
		if err != nil {
			bt.t.Errorf("QueryWorkflow: %v", err)

			return pages
		}

		var page workflowv1.LineItemsPage
		if err := encoded.Get(&page); err != nil || len(page.GetLineItems()) == 0 {
			bt.t.Errorf("query result = %v, %v; want a page of line items", &page, err)

			return pages
		}

		pages = append(pages, &page)
		last := page.GetLineItems()[len(page.GetLineItems())-1]
		query = &workflowv1.LineItemsQuery{AfterTime: last.GetCreatedAt(), AfterId: last.GetId(), PageSize: pageSize}
	}

	return pages
}

// storedInput returns what the workflow passed to StoreBill.
func (bt *billTest) storedInput() *workflowv1.StoreBillInput {
	bt.t.Helper()

	if bt.stored == nil {
		bt.t.Fatal("StoreBill was not called")
	}

	return bt.stored
}

func usdAmount(t *testing.T, minorUnits int64) *moneypb.Money {
	t.Helper()

	amount, err := money.FromMinorUnits(minorUnits, usd)
	if err != nil {
		t.Fatalf("FromMinorUnits: %v", err)
	}

	return amount
}

func gelAmount(units int64) *moneypb.Money {
	return &moneypb.Money{CurrencyCode: gel, Units: units}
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

// assertNotStored fails the test if the stored bill holds a line item with the idempotency key.
func assertNotStored(t *testing.T, stored *workflowv1.StoreBillInput, key string) {
	t.Helper()

	for _, item := range stored.GetLineItems() {
		if item.GetIdempotencyKey() == key {
			t.Errorf("line item %s was stored, want it rejected", key)
		}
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
