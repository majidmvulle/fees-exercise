package workflow

import (
	"errors"
	"fmt"

	"github.com/google/uuid"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
	moneypb "google.golang.org/genproto/googleapis/type/money"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	feesv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/v1"
	workflowv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/workflow/v1"
	"github.com/majidmvulle/fees-exercise/internal/money"
)

// activities is only used to name activity methods; the worker registers the real instance.
var activities *Activities

// billRun is one run of the workflow: the bill, its line items and what has been asked of it. Only the workflow's
// own goroutines touch it, one at a time, so it needs no locking beyond the mutex that orders storage writes.
type billRun struct {
	bill        *feesv1.Bill
	limits      *workflowv1.Limits
	lineItems   []*feesv1.LineItem
	byKey       map[string]int // Idempotency key to index into lineItems.
	recorded    bool
	itemsBytes  int64 // Upper bound of the line items' encoded size; see lineItemSizeBound.
	closeReason feesv1.CloseReason
	storage     workflow.Mutex
	closeSignal workflow.ReceiveChannel
}

// BillWorkflow owns one bill from creation until it is closed and charged.
//
// While the bill is open it accepts line items through the AddLineItem Update, storing each before acknowledging
// it. It closes on the first of a Close signal or a timer at the end of the period plus the grace period, waits for
// line items already accepted, stores the final invoice, charges the total and stores the outcome.
func BillWorkflow(ctx workflow.Context, input *workflowv1.BillWorkflowInput) (*feesv1.Bill, error) {
	run := newBillRun(ctx, input)

	if err := run.registerHandlers(ctx); err != nil {
		return nil, err
	}

	run.watchCloseTriggers(ctx)

	err := workflow.Await(ctx, func() bool {
		return run.closing() || workflow.GetInfo(ctx).GetContinueAsNewSuggested()
	})
	if err != nil {
		return nil, fmt.Errorf("waiting for the bill to close: %w", err)
	}

	if err := workflow.Await(ctx, func() bool { return workflow.AllHandlersFinished(ctx) }); err != nil {
		return nil, fmt.Errorf("waiting for accepted line items: %w", err)
	}

	// A Close signal can arrive in the same moment as the continue-as-new suggestion, before the goroutine reading
	// signals has run. Continuing as new would drop it, though its sender was told it was delivered.
	run.drainCloseSignals()

	if !run.closing() {
		return nil, workflow.NewContinueAsNewError(ctx, BillWorkflow, run.continuationInput())
	}

	return run.close(ctx)
}

// newBillRun rebuilds a run's state from its input, which is a new bill or one carried over by continue-as-new.
func newBillRun(ctx workflow.Context, input *workflowv1.BillWorkflowInput) *billRun {
	run := &billRun{
		bill:      proto.CloneOf(input.GetBill()),
		limits:    limitsWithDefaults(input.GetLimits()),
		lineItems: input.GetLineItems(),
		byKey:     make(map[string]int, len(input.GetLineItems())),
		recorded:  input.GetRecorded(),
		storage:   workflow.NewMutex(ctx),
		// Read by watchCloseTriggers, and drained before continuing as new.
		closeSignal: workflow.GetSignalChannel(ctx, SignalClose),
	}

	for i, item := range run.lineItems {
		run.byKey[item.GetIdempotencyKey()] = i
		run.itemsBytes += lineItemSizeBound(item.GetIdempotencyKey(), item.GetDescription())
	}

	return run
}

// registerHandlers registers the Initialise and AddLineItem Updates and the bill Query.
func (r *billRun) registerHandlers(ctx workflow.Context) error {
	if err := workflow.SetUpdateHandler(ctx, UpdateInitialise, r.initialise); err != nil {
		return fmt.Errorf("registering %s: %w", UpdateInitialise, err)
	}

	err := workflow.SetUpdateHandlerWithOptions(ctx, UpdateAddLineItem, r.addLineItem, workflow.UpdateHandlerOptions{
		Validator: r.validateAddLineItem,
	})
	if err != nil {
		return fmt.Errorf("registering %s: %w", UpdateAddLineItem, err)
	}

	err = workflow.SetQueryHandler(ctx, QueryBill, func() (*feesv1.Bill, error) { return proto.CloneOf(r.bill), nil })
	if err != nil {
		return fmt.Errorf("registering %s: %w", QueryBill, err)
	}

	return nil
}

// watchCloseTriggers requests a close on the first Close signal or when the bill's close time arrives.
func (r *billRun) watchCloseTriggers(ctx workflow.Context) {
	workflow.Go(ctx, func(ctx workflow.Context) {
		for r.closeSignal.Receive(ctx, nil) {
			r.requestClose(feesv1.CloseReason_CLOSE_REASON_REQUESTED)
		}
	})

	closeAt := r.bill.GetPeriodEndAt().AsTime().Add(r.bill.GetCloseGracePeriod().AsDuration())

	delay := closeAt.Sub(workflow.Now(ctx))
	if delay <= 0 {
		r.requestClose(feesv1.CloseReason_CLOSE_REASON_PERIOD_ENDED)

		return
	}

	workflow.Go(ctx, func(ctx workflow.Context) {
		if err := workflow.NewTimer(ctx, delay).Get(ctx, nil); err == nil {
			r.requestClose(feesv1.CloseReason_CLOSE_REASON_PERIOD_ENDED)
		}
	})
}

// drainCloseSignals takes any Close signal not yet read and requests the close.
func (r *billRun) drainCloseSignals() {
	for r.closeSignal.ReceiveAsync(nil) {
		r.requestClose(feesv1.CloseReason_CLOSE_REASON_REQUESTED)
	}
}

// requestClose records why the bill closes. The first trigger wins; later ones change nothing.
func (r *billRun) requestClose(reason feesv1.CloseReason) {
	if !r.closing() {
		r.closeReason = reason
	}
}

// closing reports whether a close has been requested.
func (r *billRun) closing() bool {
	return r.closeReason != feesv1.CloseReason_CLOSE_REASON_UNSPECIFIED
}

// initialise stores the bill the first time it runs and reports whether this call stored it.
func (r *billRun) initialise(ctx workflow.Context) (*workflowv1.InitialiseResult, error) {
	if err := r.storage.Lock(ctx); err != nil {
		return nil, fmt.Errorf("waiting to store the bill: %w", err)
	}
	defer r.storage.Unlock()

	if r.recorded {
		return &workflowv1.InitialiseResult{Bill: proto.CloneOf(r.bill), Created: false}, nil
	}

	activityCtx := workflow.WithActivityOptions(ctx, storageActivityOptions())
	if err := workflow.ExecuteActivity(activityCtx, activities.RecordBill, r.bill).Get(ctx, nil); err != nil {
		return nil, temporal.NewApplicationErrorWithCause("storing the bill failed", ErrorTypeStorageUnavailable, err)
	}

	r.recorded = true

	return &workflowv1.InitialiseResult{Bill: proto.CloneOf(r.bill), Created: true}, nil
}

// validateAddLineItem decides whether to accept a line item before anything is stored. It runs before the handler
// and must not change state. A rejection here leaves nothing in the workflow's history, so a new check needs no
// workflow.GetVersion: replay never runs validators for Updates the history shows as accepted.
func (r *billRun) validateAddLineItem(ctx workflow.Context, request *feesv1.AddLineItemRequest) error {
	if !r.recorded {
		return temporal.NewApplicationError("the bill is still being created", ErrorTypeBillNotReady)
	}

	if _, duplicate, err := r.checkLineItem(request); duplicate || err != nil {
		return err
	}

	if r.closing() {
		return temporal.NewApplicationError("the bill is closed", ErrorTypeBillClosed)
	}

	if workflow.Now(ctx).Before(r.bill.GetPeriodStartAt().AsTime()) {
		return temporal.NewApplicationError("the bill's billing period has not started", ErrorTypePeriodNotStarted)
	}

	return nil
}

// addLineItem converts an accepted line item into the bill's currency, stores it, then adds it to the bill. Storing
// first means a failed write leaves nothing to undo, and no reader of the workflow sees an item that might not
// persist.
func (r *billRun) addLineItem(
	ctx workflow.Context, request *feesv1.AddLineItemRequest,
) (*feesv1.AddLineItemResponse, error) {
	// A retry of a line item already added is answered without fetching a rate, so it succeeds even while the rates
	// provider is down.
	if index, duplicate, err := r.checkLineItem(request); duplicate || err != nil {
		return r.duplicateResponse(index, err)
	}

	// Converted before taking the storage lock, so a slow rates provider does not hold up the bill's other line
	// items. Fees already in the bill's currency run no activity, which keeps their history what it always was.
	item, err := r.newLineItem(ctx, request)
	if err != nil {
		return nil, err
	}

	if err := r.storage.Lock(ctx); err != nil {
		return nil, fmt.Errorf("waiting to store the line item: %w", err)
	}
	defer r.storage.Unlock()

	// Earlier line items may have been added while this one waited for the lock, so check it again. A close that
	// arrived meanwhile does not reject it: the validator already accepted it.
	index, duplicate, err := r.checkLineItem(request)
	if err != nil {
		return nil, err
	}

	if duplicate {
		return r.lineItemResponse(r.lineItems[index]), nil
	}

	total, err := money.Add(r.bill.GetTotal(), item.GetAmount())
	if err != nil {
		return nil, temporal.NewApplicationErrorWithCause("the total would overflow", ErrorTypeInvalidLineItem, err)
	}

	item.Id = newLineItemID(ctx)
	item.CreatedAt = timestamppb.New(workflow.Now(ctx))
	input := &workflowv1.RecordLineItemInput{LineItem: item, Total: total, LineItemCount: r.bill.GetLineItemCount() + 1}

	activityCtx := workflow.WithActivityOptions(ctx, storageActivityOptions())
	if err := workflow.ExecuteActivity(activityCtx, activities.RecordLineItem, input).Get(ctx, nil); err != nil {
		return nil, temporal.NewApplicationErrorWithCause("storing the line item failed",
			ErrorTypeStorageUnavailable, err)
	}

	r.byKey[item.GetIdempotencyKey()] = len(r.lineItems)
	r.lineItems = append(r.lineItems, item)
	r.itemsBytes += lineItemSizeBound(item.GetIdempotencyKey(), item.GetDescription())
	r.bill.Total = total
	r.bill.LineItemCount = input.GetLineItemCount()

	return r.lineItemResponse(item), nil
}

// newLineItem returns the line item a request asks for, with its amount in the bill's currency. A fee in another
// currency is converted at the rate the ConvertAmount activity fetches, which the history keeps, so a replay
// converts it the same way. The item has no ID or creation time yet.
func (r *billRun) newLineItem(ctx workflow.Context, request *feesv1.AddLineItemRequest) (*feesv1.LineItem, error) {
	item := &feesv1.LineItem{
		BillId:         r.bill.GetId(),
		IdempotencyKey: request.GetIdempotencyKey(),
		Description:    request.GetDescription(),
		Amount:         proto.CloneOf(request.GetAmount()),
		OriginalAmount: proto.CloneOf(request.GetAmount()),
		ExchangeRate:   "1",
	}

	if request.GetAmount().GetCurrencyCode() == r.bill.GetCurrencyCode() {
		return item, nil
	}

	input := &workflowv1.ConvertAmountInput{Amount: request.GetAmount(), CurrencyCode: r.bill.GetCurrencyCode()}
	activityCtx := workflow.WithActivityOptions(ctx, storageActivityOptions())

	var converted workflowv1.ConvertAmountResult
	if err := workflow.ExecuteActivity(activityCtx, activities.ConvertAmount, input).Get(ctx, &converted); err != nil {
		var appErr *temporal.ApplicationError
		if errors.As(err, &appErr) && appErr.Type() == ErrorTypeInvalidLineItem {
			return nil, temporal.NewApplicationErrorWithCause("the fee cannot be converted into the bill's currency",
				ErrorTypeInvalidLineItem, err)
		}

		return nil, temporal.NewApplicationErrorWithCause("no exchange rate could be fetched",
			ErrorTypeExchangeRateUnavailable, err)
	}

	item.Amount = converted.GetAmount()
	item.ExchangeRate = converted.GetExchangeRate()
	item.ExchangeRateAt = converted.GetExchangeRateAt()

	return item, nil
}

// duplicateResponse answers a line item checkLineItem found to be a repeat, or the error it found.
func (r *billRun) duplicateResponse(index int, err error) (*feesv1.AddLineItemResponse, error) {
	if err != nil {
		return nil, err
	}

	return r.lineItemResponse(r.lineItems[index]), nil
}

// checkLineItem checks a line item against the bill and the items already on it. A repeat of an earlier request
// reports duplicate and that item's index; the same key with a different description or amount is an error.
func (r *billRun) checkLineItem(request *feesv1.AddLineItemRequest) (index int, duplicate bool, err error) {
	if index, seen := r.byKey[request.GetIdempotencyKey()]; seen {
		original := r.lineItems[index]

		sameRequest := original.GetDescription() == request.GetDescription() &&
			proto.Equal(submittedAmount(original), request.GetAmount())
		if !sameRequest {
			return 0, false, temporal.NewApplicationError(
				"the idempotency key was already used for a different line item", ErrorTypeIdempotencyKeyReused)
		}

		return index, true, nil
	}

	return 0, false, r.checkNewLineItem(request)
}

// checkNewLineItem checks a new line item against the bill: its amount's currency, sign and size, and the bill's
// room for another item. A fee in another currency is checked against the total only once it is converted.
func (r *billRun) checkNewLineItem(request *feesv1.AddLineItemRequest) error {
	amount := request.GetAmount()

	minorUnits, err := money.MinorUnits(amount)
	if err != nil {
		return temporal.NewApplicationErrorWithCause("the amount is invalid", ErrorTypeInvalidLineItem, err)
	}

	if minorUnits <= 0 {
		return temporal.NewApplicationError("the amount must be positive", ErrorTypeInvalidLineItem)
	}

	if r.bill.GetLineItemCount() >= int64(r.limits.GetMaxLineItems()) {
		return temporal.NewApplicationError(
			fmt.Sprintf("the bill already holds %d line items", r.limits.GetMaxLineItems()), ErrorTypeTooManyLineItems)
	}

	itemBytes := lineItemSizeBound(request.GetIdempotencyKey(), request.GetDescription())
	if r.itemsBytes+itemBytes > r.limits.GetMaxLineItemsBytes() {
		return temporal.NewApplicationError("the bill's line items have reached their size limit",
			ErrorTypeTooManyLineItems)
	}

	if amount.GetCurrencyCode() != r.bill.GetCurrencyCode() {
		return nil
	}

	if _, err := money.Add(r.bill.GetTotal(), amount); err != nil {
		return temporal.NewApplicationErrorWithCause("the total would overflow", ErrorTypeInvalidLineItem, err)
	}

	return nil
}

// submittedAmount returns the amount a line item was submitted with. Items added before conversion existed have no
// original amount: they were always in the bill's currency, so their amount is what was submitted.
func submittedAmount(item *feesv1.LineItem) *moneypb.Money {
	if item.GetOriginalAmount() != nil {
		return item.GetOriginalAmount()
	}

	return item.GetAmount()
}

// close freezes the bill, stores the invoice, charges the total and stores the outcome. Every step is retried
// until it succeeds except the charge, which gives up after the charge retry window.
func (r *billRun) close(ctx workflow.Context) (*feesv1.Bill, error) {
	durableCtx := workflow.WithActivityOptions(ctx, durableActivityOptions())

	if !r.recorded {
		if err := workflow.ExecuteActivity(durableCtx, activities.RecordBill, r.bill).Get(ctx, nil); err != nil {
			return nil, fmt.Errorf("storing the bill: %w", err)
		}

		r.recorded = true
	}

	r.bill.Status = feesv1.BillStatus_BILL_STATUS_CLOSED
	r.bill.CloseReason = r.closeReason
	r.bill.ClosedAt = timestamppb.New(workflow.Now(ctx))
	r.bill.ChargeStatus = feesv1.ChargeStatus_CHARGE_STATUS_PENDING

	finalise := &workflowv1.FinaliseBillInput{Bill: r.bill, LineItemIds: r.lineItemIDs()}
	if err := workflow.ExecuteActivity(durableCtx, activities.FinaliseBill, finalise).Get(ctx, nil); err != nil {
		return nil, fmt.Errorf("finalising the bill: %w", err)
	}

	r.bill.ChargeStatus = r.charge(ctx)
	r.bill.ChargeCompletedAt = timestamppb.New(workflow.Now(ctx))

	if err := workflow.ExecuteActivity(durableCtx, activities.RecordBillCharge, r.bill).Get(ctx, nil); err != nil {
		return nil, fmt.Errorf("storing the charge outcome: %w", err)
	}

	return proto.CloneOf(r.bill), nil
}

// charge charges the bill's total and reports the outcome. A declined payment, or one still failing when the retry
// window ends, is FAILED.
func (r *billRun) charge(ctx workflow.Context) feesv1.ChargeStatus {
	window := r.limits.GetChargeRetryWindow().AsDuration()
	chargeCtx := workflow.WithActivityOptions(ctx, chargeActivityOptions(window))

	err := workflow.ExecuteActivity(chargeCtx, activities.ChargeBill, r.bill).Get(ctx, nil)
	if err == nil {
		return feesv1.ChargeStatus_CHARGE_STATUS_SUCCEEDED
	}

	var appErr *temporal.ApplicationError

	declined := errors.As(err, &appErr) && appErr.Type() == ErrorTypePaymentDeclined
	workflow.GetLogger(ctx).Warn("charging the bill failed",
		"bill_id", r.bill.GetId(), "declined", declined, "error", err)

	return feesv1.ChargeStatus_CHARGE_STATUS_FAILED
}

// lineItemResponse returns the line item and a copy of the bill as it stands, for an AddLineItem reply.
func (r *billRun) lineItemResponse(item *feesv1.LineItem) *feesv1.AddLineItemResponse {
	return &feesv1.AddLineItemResponse{LineItem: proto.CloneOf(item), Bill: proto.CloneOf(r.bill)}
}

// continuationInput carries the run's state into the next run.
func (r *billRun) continuationInput() *workflowv1.BillWorkflowInput {
	return &workflowv1.BillWorkflowInput{
		Bill:      r.bill,
		Limits:    r.limits,
		LineItems: r.lineItems,
		Recorded:  r.recorded,
	}
}

// lineItemIDs returns the IDs of the bill's line items, in the order they were added.
func (r *billRun) lineItemIDs() []string {
	ids := make([]string, 0, len(r.lineItems))
	for _, item := range r.lineItems {
		ids = append(ids, item.GetId())
	}

	return ids
}

// newLineItemID returns a UUIDv7, recorded as a side effect so a replay reuses the same ID.
func newLineItemID(ctx workflow.Context) string {
	var id string

	encoded := workflow.SideEffect(ctx, func(workflow.Context) any {
		return uuid.Must(uuid.NewV7()).String()
	})
	if err := encoded.Get(&id); err != nil {
		panic(fmt.Sprintf("decoding a line item ID recorded by this workflow: %v", err))
	}

	return id
}
