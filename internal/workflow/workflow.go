package workflow

import (
	"errors"
	"fmt"

	"github.com/google/uuid"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/majidmvulle/fees-exercise/internal/models"
)

// activities is only used to name activity methods; the worker registers the real instance.
var activities *Activities

// billRun is one run of the workflow: the bill, its line items and what has been asked of it. Only the workflow's
// own goroutines touch it, one at a time, so it needs no locking beyond the mutex that orders storage writes.
type billRun struct {
	bill        models.Bill
	limits      Limits
	lineItems   []models.LineItem
	byKey       map[string]int // Idempotency key to index into lineItems.
	recorded    bool
	closeReason models.CloseReason
	storage     workflow.Mutex
}

// BillWorkflow owns one bill from creation until it is closed and charged.
//
// While the bill is open it accepts line items through the AddLineItem Update, storing each before acknowledging
// it. It closes on the first of a Close signal or a timer at the end of the period plus the grace period, waits for
// line items already accepted, stores the final invoice, charges the total and stores the outcome.
func BillWorkflow(ctx workflow.Context, input BillInput) (models.Bill, error) {
	run := newBillRun(ctx, input)

	if err := run.registerHandlers(ctx); err != nil {
		return models.Bill{}, err
	}

	run.watchCloseTriggers(ctx)

	err := workflow.Await(ctx, func() bool {
		return run.closeReason != models.CloseReasonNone || workflow.GetInfo(ctx).GetContinueAsNewSuggested()
	})
	if err != nil {
		return models.Bill{}, fmt.Errorf("waiting for the bill to close: %w", err)
	}

	if err := workflow.Await(ctx, func() bool { return workflow.AllHandlersFinished(ctx) }); err != nil {
		return models.Bill{}, fmt.Errorf("waiting for accepted line items: %w", err)
	}

	if run.closeReason == models.CloseReasonNone {
		return models.Bill{}, workflow.NewContinueAsNewError(ctx, BillWorkflow, run.continuationInput())
	}

	return run.close(ctx)
}

// newBillRun rebuilds a run's state from its input, which is a new bill or one carried over by continue-as-new.
func newBillRun(ctx workflow.Context, input BillInput) *billRun {
	run := &billRun{
		bill:      input.Bill,
		limits:    input.Limits.withDefaults(),
		lineItems: input.LineItems,
		byKey:     make(map[string]int, len(input.LineItems)),
		recorded:  input.Recorded,
		storage:   workflow.NewMutex(ctx),
	}

	for i, item := range run.lineItems {
		run.byKey[item.IdempotencyKey] = i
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

	if err := workflow.SetQueryHandler(ctx, QueryBill, func() (models.Bill, error) { return r.bill, nil }); err != nil {
		return fmt.Errorf("registering %s: %w", QueryBill, err)
	}

	return nil
}

// watchCloseTriggers requests a close on the first Close signal or when the bill's close time arrives.
func (r *billRun) watchCloseTriggers(ctx workflow.Context) {
	signals := workflow.GetSignalChannel(ctx, SignalClose)

	workflow.Go(ctx, func(ctx workflow.Context) {
		for signals.Receive(ctx, nil) {
			r.requestClose(models.CloseReasonRequested)
		}
	})

	delay := r.bill.CloseAt().Sub(workflow.Now(ctx))
	if delay <= 0 {
		r.requestClose(models.CloseReasonPeriodEnded)

		return
	}

	workflow.Go(ctx, func(ctx workflow.Context) {
		if err := workflow.NewTimer(ctx, delay).Get(ctx, nil); err == nil {
			r.requestClose(models.CloseReasonPeriodEnded)
		}
	})
}

// requestClose records why the bill closes. The first trigger wins; later ones change nothing.
func (r *billRun) requestClose(reason models.CloseReason) {
	if r.closeReason == models.CloseReasonNone {
		r.closeReason = reason
	}
}

// initialise stores the bill the first time it runs and reports whether this call stored it.
func (r *billRun) initialise(ctx workflow.Context) (InitialiseResult, error) {
	if err := r.storage.Lock(ctx); err != nil {
		return InitialiseResult{}, fmt.Errorf("waiting to store the bill: %w", err)
	}
	defer r.storage.Unlock()

	if r.recorded {
		return InitialiseResult{Bill: r.bill, Created: false}, nil
	}

	activityCtx := workflow.WithActivityOptions(ctx, storageActivityOptions())
	if err := workflow.ExecuteActivity(activityCtx, activities.RecordBill, r.bill).Get(ctx, nil); err != nil {
		return InitialiseResult{}, temporal.NewApplicationErrorWithCause("storing the bill failed",
			ErrorTypeStorageUnavailable, err)
	}

	r.recorded = true

	return InitialiseResult{Bill: r.bill, Created: true}, nil
}

// validateAddLineItem decides whether to accept a line item before anything is stored. It runs before the handler
// and must not change state.
func (r *billRun) validateAddLineItem(request AddLineItemRequest) error {
	if !r.recorded {
		return temporal.NewApplicationError("the bill is still being created", ErrorTypeBillNotReady)
	}

	if _, duplicate, err := r.checkLineItem(request); duplicate || err != nil {
		return err
	}

	if r.closeReason != models.CloseReasonNone {
		return temporal.NewApplicationError("the bill is closed", ErrorTypeBillClosed)
	}

	return nil
}

// addLineItem stores an accepted line item, then adds it to the bill. Storing first means a failed write leaves
// nothing to undo, and no reader of the workflow sees an item that might not persist.
func (r *billRun) addLineItem(ctx workflow.Context, request AddLineItemRequest) (AddLineItemResult, error) {
	if err := r.storage.Lock(ctx); err != nil {
		return AddLineItemResult{}, fmt.Errorf("waiting to store the line item: %w", err)
	}
	defer r.storage.Unlock()

	// Earlier line items may have been added while this one waited for the lock, so check it again. A close that
	// arrived meanwhile does not reject it: the validator already accepted it.
	index, duplicate, err := r.checkLineItem(request)
	if err != nil {
		return AddLineItemResult{}, err
	}

	if duplicate {
		return AddLineItemResult{LineItem: r.lineItems[index], Bill: r.bill}, nil
	}

	item := models.LineItem{
		ID:             newLineItemID(ctx),
		BillID:         r.bill.ID,
		IdempotencyKey: request.IdempotencyKey,
		Description:    request.Description,
		Amount:         request.Amount,
		CreatedAt:      workflow.Now(ctx),
	}

	total, err := r.bill.Total.Add(item.Amount)
	if err != nil {
		return AddLineItemResult{}, temporal.NewApplicationErrorWithCause("the total would overflow",
			ErrorTypeInvalidLineItem, err)
	}

	input := RecordLineItemInput{LineItem: item, Total: total, LineItemCount: r.bill.LineItemCount + 1}

	activityCtx := workflow.WithActivityOptions(ctx, storageActivityOptions())
	if err := workflow.ExecuteActivity(activityCtx, activities.RecordLineItem, input).Get(ctx, nil); err != nil {
		return AddLineItemResult{}, temporal.NewApplicationErrorWithCause("storing the line item failed",
			ErrorTypeStorageUnavailable, err)
	}

	r.byKey[item.IdempotencyKey] = len(r.lineItems)
	r.lineItems = append(r.lineItems, item)
	r.bill.Total = input.Total
	r.bill.LineItemCount = input.LineItemCount

	return AddLineItemResult{LineItem: item, Bill: r.bill}, nil
}

// checkLineItem checks a line item against the bill and the items already on it. A repeat of an earlier request
// reports duplicate and that item's index; the same key with a different description or amount is an error.
func (r *billRun) checkLineItem(request AddLineItemRequest) (index int, duplicate bool, err error) {
	if index, seen := r.byKey[request.IdempotencyKey]; seen {
		original := r.lineItems[index]
		if original.Description != request.Description || original.Amount != request.Amount {
			return 0, false, temporal.NewApplicationError(
				"the idempotency key was already used for a different line item", ErrorTypeIdempotencyKeyReused)
		}

		return index, true, nil
	}

	switch {
	case request.Amount.Currency() != r.bill.Currency:
		return 0, false, temporal.NewApplicationErrorWithCause("the amount is not in the bill's currency",
			ErrorTypeInvalidLineItem, models.ErrCurrencyMismatch)
	case !request.Amount.IsPositive():
		return 0, false, temporal.NewApplicationError("the amount must be positive", ErrorTypeInvalidLineItem)
	case r.bill.LineItemCount >= int64(r.limits.MaxLineItems):
		return 0, false, temporal.NewApplicationError(
			fmt.Sprintf("the bill already holds %d line items", r.limits.MaxLineItems), ErrorTypeTooManyLineItems)
	}

	if _, err := r.bill.Total.Add(request.Amount); err != nil {
		return 0, false, temporal.NewApplicationErrorWithCause("the total would overflow", ErrorTypeInvalidLineItem, err)
	}

	return 0, false, nil
}

// close freezes the bill, stores the invoice, charges the total and stores the outcome. Every step is retried
// until it succeeds except the charge, which gives up after the charge retry window.
func (r *billRun) close(ctx workflow.Context) (models.Bill, error) {
	durableCtx := workflow.WithActivityOptions(ctx, durableActivityOptions())

	if !r.recorded {
		if err := workflow.ExecuteActivity(durableCtx, activities.RecordBill, r.bill).Get(ctx, nil); err != nil {
			return models.Bill{}, fmt.Errorf("storing the bill: %w", err)
		}

		r.recorded = true
	}

	r.bill.Status = models.BillStatusClosed
	r.bill.CloseReason = r.closeReason
	r.bill.ClosedAt = workflow.Now(ctx)
	r.bill.ChargeStatus = models.ChargeStatusPending

	finalise := FinaliseBillInput{Bill: r.bill, LineItemIDs: r.lineItemIDs()}
	if err := workflow.ExecuteActivity(durableCtx, activities.FinaliseBill, finalise).Get(ctx, nil); err != nil {
		return models.Bill{}, fmt.Errorf("finalising the bill: %w", err)
	}

	r.bill.ChargeStatus = r.charge(ctx)
	r.bill.ChargeCompletedAt = workflow.Now(ctx)

	if err := workflow.ExecuteActivity(durableCtx, activities.RecordBillCharge, r.bill).Get(ctx, nil); err != nil {
		return models.Bill{}, fmt.Errorf("storing the charge outcome: %w", err)
	}

	return r.bill, nil
}

// charge charges the bill's total and reports the outcome. A declined payment, or one still failing when the retry
// window ends, is FAILED.
func (r *billRun) charge(ctx workflow.Context) models.ChargeStatus {
	chargeCtx := workflow.WithActivityOptions(ctx, chargeActivityOptions(r.limits.ChargeRetryWindow))

	err := workflow.ExecuteActivity(chargeCtx, activities.ChargeBill, r.bill).Get(ctx, nil)
	if err == nil {
		return models.ChargeStatusSucceeded
	}

	var appErr *temporal.ApplicationError

	declined := errors.As(err, &appErr) && appErr.Type() == ErrorTypePaymentDeclined
	workflow.GetLogger(ctx).Warn("charging the bill failed", "bill_id", r.bill.ID, "declined", declined, "error", err)

	return models.ChargeStatusFailed
}

// continuationInput carries the run's state into the next run.
func (r *billRun) continuationInput() BillInput {
	return BillInput{Bill: r.bill, Limits: r.limits, LineItems: r.lineItems, Recorded: r.recorded}
}

// lineItemIDs returns the IDs of the bill's line items, in the order they were added.
func (r *billRun) lineItemIDs() []uuid.UUID {
	ids := make([]uuid.UUID, 0, len(r.lineItems))
	for _, item := range r.lineItems {
		ids = append(ids, item.ID)
	}

	return ids
}

// newLineItemID returns a UUIDv7, recorded as a side effect so a replay reuses the same ID.
func newLineItemID(ctx workflow.Context) uuid.UUID {
	var id uuid.UUID

	encoded := workflow.SideEffect(ctx, func(workflow.Context) any {
		return uuid.Must(uuid.NewV7())
	})
	if err := encoded.Get(&id); err != nil {
		panic(fmt.Sprintf("decoding a line item ID recorded by this workflow: %v", err))
	}

	return id
}
