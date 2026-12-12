package workflow_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/mock"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	sdkworkflow "go.temporal.io/sdk/workflow"

	"github.com/majidmvulle/fees-exercise/internal/models"
	"github.com/majidmvulle/fees-exercise/internal/workflow"
)

const (
	customerID  = "cust_42"
	gracePeriod = 24 * time.Hour
	feeText     = "fee"
)

var (
	startTime   = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	periodEnd   = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	errDatabase = errors.New("database unavailable")
)

// billTest drives one workflow run in Temporal's test environment, with every activity mocked.
type billTest struct {
	t          *testing.T
	env        *testsuite.TestWorkflowEnvironment
	activities *workflow.Activities
	input      workflow.BillInput
	finalised  *workflow.FinaliseBillInput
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
	first := bt.addAt(2*time.Minute, "fee-1", "Wire fee", usd(t, 1500))
	second := bt.addAt(3*time.Minute, "fee-2", "FX markup", usd(t, 250))
	bt.signalCloseAt(time.Hour)

	bill := bt.run()

	assertCompleted(t, initialise)
	assertCompleted(t, first)
	assertCompleted(t, second)

	if !resultOf[workflow.InitialiseResult](t, initialise).Created {
		t.Error("first Initialise reported Created = false, want true")
	}

	assertMoney(t, bill.Total, 1750)
	assertBillClosed(t, bill, models.CloseReasonRequested, models.ChargeStatusSucceeded)

	if bill.LineItemCount != 2 {
		t.Errorf("LineItemCount = %d, want 2", bill.LineItemCount)
	}

	if want := startTime.Add(time.Hour); !bill.ClosedAt.Equal(want) {
		t.Errorf("ClosedAt = %s, want %s", bill.ClosedAt, want)
	}

	finalised := bt.lastFinaliseInput()
	if len(finalised.LineItemIDs) != 2 || finalised.Bill.Status != models.BillStatusClosed {
		t.Errorf("FinaliseBill got %d line items and status %s, want 2 and CLOSED",
			len(finalised.LineItemIDs), finalised.Bill.Status)
	}
}

func TestBillWorkflow_ClosesWhenThePeriodAndGraceHavePassed(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.allowStorageAndCharge()
	bt.updateAt(time.Minute, workflow.UpdateInitialise, "init")

	bill := bt.run()

	assertBillClosed(t, bill, models.CloseReasonPeriodEnded, models.ChargeStatusSucceeded)

	if want := periodEnd.Add(gracePeriod); !bill.ClosedAt.Equal(want) {
		t.Errorf("ClosedAt = %s, want %s", bill.ClosedAt, want)
	}
}

func TestBillWorkflow_ClosesAtOnceWhenTheCloseTimeHasAlreadyPassed(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.allowStorageAndCharge()
	bt.input.Bill.PeriodEnd = startTime.Add(-48 * time.Hour)

	bill := bt.run()

	assertBillClosed(t, bill, models.CloseReasonPeriodEnded, models.ChargeStatusSucceeded)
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

	if resultOf[workflow.InitialiseResult](t, second).Created {
		t.Error("second Initialise reported Created = true, want false")
	}

	bt.env.AssertNumberOfCalls(t, "RecordBill", 1)
}

func TestBillWorkflow_RejectsInvalidLineItems(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		limits   workflow.Limits
		total    int64
		request  workflow.AddLineItemRequest
		wantType string
	}{
		{
			name:     "wrong currency",
			request:  workflow.AddLineItemRequest{IdempotencyKey: "k", Description: feeText, Amount: gel(t, 100)},
			wantType: workflow.ErrorTypeInvalidLineItem,
		},
		{
			name:     "zero amount",
			request:  workflow.AddLineItemRequest{IdempotencyKey: "k", Description: feeText, Amount: usd(t, 0)},
			wantType: workflow.ErrorTypeInvalidLineItem,
		},
		{
			name:     "total would overflow",
			total:    1<<63 - 1,
			request:  workflow.AddLineItemRequest{IdempotencyKey: "k", Description: feeText, Amount: usd(t, 1)},
			wantType: workflow.ErrorTypeInvalidLineItem,
		},
		{
			name:     "bill is full",
			limits:   workflow.Limits{MaxLineItems: 1},
			request:  workflow.AddLineItemRequest{IdempotencyKey: "k2", Description: feeText, Amount: usd(t, 1)},
			wantType: workflow.ErrorTypeTooManyLineItems,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			bt := newBillTest(t)
			bt.allowStorageAndCharge()
			bt.input.Limits = tt.limits
			bt.input.Recorded = true
			bt.input.Bill.Total = usd(t, tt.total)

			if tt.limits.MaxLineItems == 1 {
				bt.input.LineItems = []models.LineItem{lineItem(t, "k1", "earlier", 1)}
				bt.input.Bill.LineItemCount = 1
			}

			outcome := bt.updateAt(time.Minute, workflow.UpdateAddLineItem, "add", tt.request)
			bt.signalCloseAt(time.Hour)
			bt.run()

			assertRejected(t, outcome, tt.wantType)
			bt.env.AssertNotCalled(t, "RecordLineItem", mock.Anything, mock.Anything)
		})
	}
}

func TestBillWorkflow_RejectsLineItemsBeforeTheBillIsStored(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.allowStorageAndCharge()

	outcome := bt.addAt(time.Minute, "fee-1", "Wire fee", usd(t, 100))
	bt.signalCloseAt(time.Hour)
	bt.run()

	assertRejected(t, outcome, workflow.ErrorTypeBillNotReady)
}

func TestBillWorkflow_RejectsLineItemsOnceClosing(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.allowStorage()
	bt.env.OnActivity(bt.activities.ChargeBill, mock.Anything, mock.Anything).After(time.Hour).Return(nil)
	bt.input.Recorded = true

	bt.signalCloseAt(time.Minute)
	outcome := bt.addAt(10*time.Minute, "late-fee", "Late fee", usd(t, 100))

	bill := bt.run()

	assertRejected(t, outcome, workflow.ErrorTypeBillClosed)

	if bill.LineItemCount != 0 {
		t.Errorf("LineItemCount = %d, want 0", bill.LineItemCount)
	}
}

func TestBillWorkflow_RepeatedKeyReturnsTheOriginalLineItem(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.allowStorageAndCharge()
	bt.input.Recorded = true

	first := bt.addAt(time.Minute, "fee-1", "Wire fee", usd(t, 1500))
	retry := bt.addAt(2*time.Minute, "fee-1", "Wire fee", usd(t, 1500))
	bt.signalCloseAt(time.Hour)

	bill := bt.run()

	assertCompleted(t, first)
	assertCompleted(t, retry)

	original := resultOf[workflow.AddLineItemResult](t, first).LineItem
	if repeated := resultOf[workflow.AddLineItemResult](t, retry).LineItem; repeated.ID != original.ID {
		t.Errorf("retry returned line item %s, want the original %s", repeated.ID, original.ID)
	}

	assertMoney(t, bill.Total, 1500)
	bt.env.AssertNumberOfCalls(t, "RecordLineItem", 1)
}

func TestBillWorkflow_RejectsAKeyReusedForADifferentLineItem(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.allowStorageAndCharge()
	bt.input.Recorded = true

	bt.addAt(time.Minute, "fee-1", "Wire fee", usd(t, 1500))
	reused := bt.addAt(2*time.Minute, "fee-1", "Wire fee", usd(t, 9999))
	bt.signalCloseAt(time.Hour)

	bill := bt.run()

	assertRejected(t, reused, workflow.ErrorTypeIdempotencyKeyReused)
	assertMoney(t, bill.Total, 1500)
}

func TestBillWorkflow_FailedStorageLeavesTheBillUnchanged(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.input.Recorded = true
	// Registered first, so its three failures (one call and two retries) come before the success allowStorage adds.
	bt.env.OnActivity(bt.activities.RecordLineItem, mock.Anything, mock.Anything).Return(errDatabase).Times(3)
	bt.allowStorageAndCharge()

	failed := bt.addAt(time.Minute, "fee-1", "Wire fee", usd(t, 1500))
	retried := bt.addAt(time.Hour, "fee-1", "Wire fee", usd(t, 1500))
	bt.signalCloseAt(2 * time.Hour)

	bill := bt.run()

	if !failed.done || !hasErrorType(failed.err, workflow.ErrorTypeStorageUnavailable) {
		t.Fatalf("first add = %+v, want it to fail with %s", failed, workflow.ErrorTypeStorageUnavailable)
	}

	assertCompleted(t, retried)
	assertMoney(t, bill.Total, 1500)

	if bill.LineItemCount != 1 {
		t.Errorf("LineItemCount = %d, want 1", bill.LineItemCount)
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

	assertBillClosed(t, bill, models.CloseReasonRequested, models.ChargeStatusFailed)
	bt.env.AssertNumberOfCalls(t, "ChargeBill", 1)
}

func TestBillWorkflow_ResumesStateCarriedByContinueAsNew(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.allowStorageAndCharge()
	bt.input.Recorded = true
	bt.input.LineItems = []models.LineItem{lineItem(t, "fee-1", "Wire fee", 1500)}
	bt.input.Bill.Total = usd(t, 1500)
	bt.input.Bill.LineItemCount = 1

	retry := bt.addAt(time.Minute, "fee-1", "Wire fee", usd(t, 1500))
	next := bt.addAt(2*time.Minute, "fee-2", "FX markup", usd(t, 250))
	bt.signalCloseAt(time.Hour)

	bill := bt.run()

	assertCompleted(t, retry)
	assertCompleted(t, next)
	assertMoney(t, bill.Total, 1750)

	if ids := bt.lastFinaliseInput().LineItemIDs; len(ids) != 2 || ids[0] != bt.input.LineItems[0].ID {
		t.Errorf("FinaliseBill line items = %v, want the carried item first, then the new one", ids)
	}

	bt.env.AssertNumberOfCalls(t, "RecordLineItem", 1)
}

func TestBillWorkflow_ContinuesAsNewWithItsStateWhenSuggested(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.allowStorageAndCharge()
	bt.input.Recorded = true

	bt.addAt(time.Minute, "fee-1", "Wire fee", usd(t, 1500))
	bt.env.RegisterDelayedCallback(func() { bt.env.SetContinueAsNewSuggested(true) }, 2*time.Minute)

	bt.env.ExecuteWorkflow(workflow.BillWorkflow, bt.input)

	var continued *sdkworkflow.ContinueAsNewError
	if err := bt.env.GetWorkflowError(); !errors.As(err, &continued) {
		t.Fatalf("workflow error = %v, want continue-as-new", err)
	}

	var next workflow.BillInput
	if err := converter.GetDefaultDataConverter().FromPayloads(continued.Input, &next); err != nil {
		t.Fatalf("decoding the next run's input: %v", err)
	}

	if !next.Recorded || len(next.LineItems) != 1 || next.LineItems[0].IdempotencyKey != "fee-1" {
		t.Errorf("next run's input = recorded %t with %d line items, want recorded with fee-1",
			next.Recorded, len(next.LineItems))
	}

	assertMoney(t, next.Bill.Total, 1500)

	if next.Limits.MaxLineItems != workflow.DefaultMaxLineItems {
		t.Errorf("next run's MaxLineItems = %d, want the default %d", next.Limits.MaxLineItems,
			workflow.DefaultMaxLineItems)
	}
}

func TestBillWorkflow_QueryReturnsTheBill(t *testing.T) {
	t.Parallel()

	bt := newBillTest(t)
	bt.allowStorageAndCharge()
	bt.input.Recorded = true
	bt.addAt(time.Minute, "fee-1", "Wire fee", usd(t, 1500))

	var queried models.Bill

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

	if queried.Status != models.BillStatusOpen || queried.LineItemCount != 1 {
		t.Errorf("queried bill = %s with %d line items, want OPEN with 1", queried.Status, queried.LineItemCount)
	}

	assertMoney(t, queried.Total, 1500)
}

func newBillTest(t *testing.T) *billTest {
	t.Helper()

	var suite testsuite.WorkflowTestSuite

	env := suite.NewTestWorkflowEnvironment()
	env.SetStartTime(startTime)

	activities := workflow.NewActivities(nil, nil)
	env.RegisterActivity(activities)

	periodStart := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	return &billTest{
		t:          t,
		env:        env,
		activities: activities,
		input: workflow.BillInput{
			Bill: models.Bill{
				ID:               models.BillID(customerID, periodStart),
				CustomerID:       customerID,
				Currency:         models.CurrencyUSD,
				Status:           models.BillStatusOpen,
				PeriodStart:      periodStart,
				PeriodEnd:        periodEnd,
				CloseGracePeriod: gracePeriod,
				Total:            usd(t, 0),
				CreatedAt:        startTime,
			},
		},
	}
}

// allowStorage lets every storage activity succeed.
func (bt *billTest) allowStorage() {
	bt.env.OnActivity(bt.activities.RecordBill, mock.Anything, mock.Anything).Return(nil)
	bt.env.OnActivity(bt.activities.RecordLineItem, mock.Anything, mock.Anything).Return(nil)
	bt.env.OnActivity(bt.activities.FinaliseBill, mock.Anything, mock.Anything).Return(
		func(_ context.Context, input workflow.FinaliseBillInput) error {
			bt.finalised = &input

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

// addAt sends an AddLineItem Update after delay, with the idempotency key as its Update ID like the API does.
func (bt *billTest) addAt(delay time.Duration, key, description string, amount models.Money) *updateOutcome {
	request := workflow.AddLineItemRequest{IdempotencyKey: key, Description: description, Amount: amount}

	return bt.updateAt(delay, workflow.UpdateAddLineItem, key+"@"+delay.String(), request)
}

// signalCloseAt sends the Close signal after delay.
func (bt *billTest) signalCloseAt(delay time.Duration) {
	bt.env.RegisterDelayedCallback(func() { bt.env.SignalWorkflow(workflow.SignalClose, nil) }, delay)
}

// run executes the workflow to completion and returns the final bill.
func (bt *billTest) run() models.Bill {
	bt.t.Helper()

	bt.env.ExecuteWorkflow(workflow.BillWorkflow, bt.input)

	if !bt.env.IsWorkflowCompleted() {
		bt.t.Fatal("workflow did not complete")
	}

	if err := bt.env.GetWorkflowError(); err != nil {
		bt.t.Fatalf("workflow failed: %v", err)
	}

	var bill models.Bill
	if err := bt.env.GetWorkflowResult(&bill); err != nil {
		bt.t.Fatalf("decoding workflow result: %v", err)
	}

	return bill
}

// lastFinaliseInput returns what the workflow passed to FinaliseBill.
func (bt *billTest) lastFinaliseInput() workflow.FinaliseBillInput {
	bt.t.Helper()

	if bt.finalised == nil {
		bt.t.Fatal("FinaliseBill was not called")
	}

	return *bt.finalised
}

func usd(t *testing.T, minorUnits int64) models.Money {
	t.Helper()

	return money(t, minorUnits, models.CurrencyUSD)
}

func gel(t *testing.T, minorUnits int64) models.Money {
	t.Helper()

	return money(t, minorUnits, models.CurrencyGEL)
}

func money(t *testing.T, minorUnits int64, currency models.Currency) models.Money {
	t.Helper()

	amount, err := models.NewMoney(minorUnits, currency)
	if err != nil {
		t.Fatalf("NewMoney: %v", err)
	}

	return amount
}

func lineItem(t *testing.T, key, description string, minorUnits int64) models.LineItem {
	t.Helper()

	return models.LineItem{
		ID:             uuid.Must(uuid.NewV7()),
		BillID:         models.BillID(customerID, startTime),
		IdempotencyKey: key,
		Description:    description,
		Amount:         usd(t, minorUnits),
		CreatedAt:      startTime,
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

func assertBillClosed(t *testing.T, bill models.Bill, reason models.CloseReason, charge models.ChargeStatus) {
	t.Helper()

	if bill.Status != models.BillStatusClosed || bill.CloseReason != reason || bill.ChargeStatus != charge {
		t.Errorf("bill = %s/%s/%s, want CLOSED/%s/%s", bill.Status, bill.CloseReason, bill.ChargeStatus, reason, charge)
	}

	if bill.ChargeCompletedAt.IsZero() {
		t.Error("ChargeCompletedAt is unset")
	}
}

func assertMoney(t *testing.T, got models.Money, wantMinorUnits int64) {
	t.Helper()

	if got.MinorUnits() != wantMinorUnits || got.Currency() != models.CurrencyUSD {
		t.Errorf("amount = %s, want %d USD minor units", got, wantMinorUnits)
	}
}

func hasErrorType(err error, wantType string) bool {
	var appErr *temporal.ApplicationError

	return errors.As(err, &appErr) && appErr.Type() == wantType
}
