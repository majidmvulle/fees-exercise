package workflow

import (
	"cmp"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	feesv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/v1"
	workflowv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/workflow/v1"
	"github.com/majidmvulle/fees-exercise/internal/money"
)

// activities is only used to name activity methods; the worker registers the real instance.
var activities *Activities

// billRun is the workflow's state: the bill, its line items and what has been asked of it. While the bill is open
// this is the only copy of it. Only the workflow's own goroutines touch it, one at a time, and none yields between
// reading and changing it, so it needs no locking.
type billRun struct {
	bill        *feesv1.Bill
	limits      *workflowv1.Limits
	lineItems   []*feesv1.LineItem
	byKey       map[string]int // Idempotency key to index into lineItems.
	initialised bool
	itemsBytes  int64 // Upper bound of the line items' encoded size; see lineItemSizeBound.
	closeReason feesv1.CloseReason
}

// BillWorkflow owns one bill from creation until it is closed, charged and stored.
//
// While the bill is open it accepts line items through the AddLineItem Update and answers reads through Queries;
// nothing is stored outside Temporal. It closes on the first of a Close signal or a timer at the end of the period
// plus the grace period, waits for line items already accepted, charges the total, and finally stores the bill and its
// line items in Postgres, where the API reads it once the workflow has finished.
func BillWorkflow(ctx workflow.Context, input *workflowv1.BillWorkflowInput) (*feesv1.Bill, error) {
	run := &billRun{
		bill:   proto.CloneOf(input.GetBill()),
		limits: LimitsWithDefaults(input.GetLimits()),
		byKey:  make(map[string]int),
	}

	if err := run.registerHandlers(ctx); err != nil {
		return nil, err
	}

	run.watchCloseTriggers(ctx)

	if err := workflow.Await(ctx, run.closing); err != nil {
		return nil, fmt.Errorf("waiting for the bill to close: %w", err)
	}

	if err := workflow.Await(ctx, func() bool { return workflow.AllHandlersFinished(ctx) }); err != nil {
		return nil, fmt.Errorf("waiting for accepted line items: %w", err)
	}

	return run.close(ctx)
}

// registerHandlers registers the Initialise and AddLineItem Updates and the Queries.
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

	if err := workflow.SetQueryHandler(ctx, QueryLineItems, r.lineItemsPage); err != nil {
		return fmt.Errorf("registering %s: %w", QueryLineItems, err)
	}

	return nil
}

// watchCloseTriggers requests a close on the first Close signal or when the bill's close time arrives.
func (r *billRun) watchCloseTriggers(ctx workflow.Context) {
	workflow.Go(ctx, func(ctx workflow.Context) {
		closeSignal := workflow.GetSignalChannel(ctx, SignalClose)
		for closeSignal.Receive(ctx, nil) {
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

// initialise returns the bill, and whether this is the first Initialise: the one the workflow was started with.
func (r *billRun) initialise(workflow.Context) (*workflowv1.InitialiseResult, error) {
	created := !r.initialised
	r.initialised = true

	return &workflowv1.InitialiseResult{Bill: proto.CloneOf(r.bill), Created: created}, nil
}

// validateAddLineItem decides whether to accept a line item. It runs before the handler and must not change state.
// Replay never runs validators for Updates the history shows as accepted, so the rules only it applies (checkRequest,
// the closed bill, the month) can change without workflow.GetVersion. Rules the handler applies too (checkLineItem)
// run again on replay, and changing them needs it.
func (r *billRun) validateAddLineItem(ctx workflow.Context, request *feesv1.AddLineItemRequest) error {
	if _, duplicate, err := r.duplicateOf(request); duplicate || err != nil {
		return err
	}

	if err := checkRequest(request); err != nil {
		return err
	}

	if err := r.checkRoom(request); err != nil {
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

// addLineItem converts an accepted line item into the bill's currency and adds it to the bill.
func (r *billRun) addLineItem(
	ctx workflow.Context, request *feesv1.AddLineItemRequest,
) (*feesv1.AddLineItemResponse, error) {
	// A retry of a line item already added is answered without fetching a rate, so it succeeds even while the rates
	// provider is down.
	if index, duplicate, err := r.checkLineItem(request); duplicate || err != nil {
		return r.duplicateResponse(index, err)
	}

	// Fees already in the bill's currency run no activity, so they are added without yielding.
	item, err := r.newLineItem(ctx, request)
	if err != nil {
		return nil, err
	}

	// Other line items may have been added while a conversion ran, so check this one again. Nothing below yields, so
	// no other handler runs between this check and the change. A close that arrived meanwhile does not reject the
	// item: the validator already accepted it.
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

	r.byKey[item.GetIdempotencyKey()] = len(r.lineItems)
	r.lineItems = append(r.lineItems, item)
	r.itemsBytes += lineItemSizeBound(item.GetIdempotencyKey(), item.GetDescription())
	r.bill.Total = total
	r.bill.LineItemCount++

	if err := r.publish(ctx); err != nil {
		return nil, err
	}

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
	activityCtx := workflow.WithActivityOptions(ctx, conversionActivityOptions())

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

// checkLineItem checks an accepted line item against the bill as it is now, which may have changed since the
// validator ran: other items may have been added while this one was converted. It runs in the handler, so on replay
// too, and applies only rules whose inputs the history fixes: the items already added and the bill's limits.
func (r *billRun) checkLineItem(request *feesv1.AddLineItemRequest) (index int, duplicate bool, err error) {
	if index, duplicate, err := r.duplicateOf(request); duplicate || err != nil {
		return index, duplicate, err
	}

	return 0, false, r.checkRoom(request)
}

// duplicateOf looks the line item's idempotency key up among the items already added. A repeat of an earlier request
// reports duplicate and that item's index; the same key with a different description or amount is an error.
func (r *billRun) duplicateOf(request *feesv1.AddLineItemRequest) (index int, duplicate bool, err error) {
	if index, seen := r.byKey[request.GetIdempotencyKey()]; seen {
		original := r.lineItems[index]

		sameRequest := original.GetDescription() == request.GetDescription() &&
			proto.Equal(original.GetOriginalAmount(), request.GetAmount())
		if !sameRequest {
			return 0, false, temporal.NewApplicationError(
				"the idempotency key was already used for a different line item", ErrorTypeIdempotencyKeyReused)
		}

		return index, true, nil
	}

	return 0, false, nil
}

// checkRequest checks what a new line item's request says on its own: an amount in whole minor units of its
// currency, and positive. Only the validator applies it.
func checkRequest(request *feesv1.AddLineItemRequest) error {
	minorUnits, err := money.MinorUnits(request.GetAmount())
	if err != nil {
		return temporal.NewApplicationErrorWithCause("the amount is invalid", ErrorTypeInvalidLineItem, err)
	}

	if minorUnits <= 0 {
		return temporal.NewApplicationError("the amount must be positive", ErrorTypeInvalidLineItem)
	}

	return nil
}

// checkRoom checks that the bill has room for a new line item: under its limits on line items and their size, and
// with a total that won't overflow. A fee in another currency is checked against the total only once it is converted.
func (r *billRun) checkRoom(request *feesv1.AddLineItemRequest) error {
	amount := request.GetAmount()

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

// close freezes the bill, charges the total and stores the finished bill. Both are retried until they succeed; only
// a declined charge ends early.
func (r *billRun) close(ctx workflow.Context) (*feesv1.Bill, error) {
	r.bill.Status = feesv1.BillStatus_BILL_STATUS_CLOSED
	r.bill.CloseReason = r.closeReason
	r.bill.ClosedAt = timestamppb.New(workflow.Now(ctx))
	r.bill.ChargeStatus = feesv1.ChargeStatus_CHARGE_STATUS_PENDING

	closed := SearchAttributeBillStatus.ValueSet(statusKey(r.bill))
	if err := workflow.UpsertTypedSearchAttributes(ctx, closed); err != nil {
		return nil, fmt.Errorf("marking the bill closed in visibility: %w", err)
	}

	if err := r.publish(ctx); err != nil {
		return nil, err
	}

	r.bill.ChargeStatus = r.charge(ctx)
	r.bill.ChargeCompletedAt = timestamppb.New(workflow.Now(ctx))

	if err := r.publish(ctx); err != nil {
		return nil, err
	}

	storeCtx := workflow.WithActivityOptions(ctx, durableActivityOptions())
	store := &workflowv1.StoreBillInput{Bill: r.bill, LineItems: r.lineItems}

	if err := workflow.ExecuteActivity(storeCtx, activities.StoreBill, store).Get(ctx, nil); err != nil {
		return nil, fmt.Errorf("storing the finished bill: %w", err)
	}

	return proto.CloneOf(r.bill), nil
}

// charge charges the bill's total and reports the outcome. Only a declined payment is FAILED: any other failure is
// retried until the provider answers, and until then the bill shows the charge as PENDING.
func (r *billRun) charge(ctx workflow.Context) feesv1.ChargeStatus {
	chargeCtx := workflow.WithActivityOptions(ctx, durableActivityOptions())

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

// publish copies the bill into the workflow's memo, where ListBills reads bills that are still running without
// asking each workflow.
func (r *billRun) publish(ctx workflow.Context) error {
	if err := workflow.UpsertMemo(ctx, map[string]any{MemoBill: proto.CloneOf(r.bill)}); err != nil {
		return fmt.Errorf("publishing the bill: %w", err)
	}

	return nil
}

// lineItemsPage answers the LineItems Query: the line items after the query's position, ordered by created_at, then
// ID, as the stored line items are listed, so a listing can continue in Postgres once the bill is stored there.
func (r *billRun) lineItemsPage(query *workflowv1.LineItemsQuery) (*workflowv1.LineItemsPage, error) {
	after := func(item *feesv1.LineItem) bool {
		if query.GetAfterTime() == nil {
			return true
		}

		if byTime := item.GetCreatedAt().AsTime().Compare(query.GetAfterTime().AsTime()); byTime != 0 {
			return byTime > 0
		}

		return item.GetId() > query.GetAfterId()
	}

	var page []*feesv1.LineItem

	for _, item := range r.lineItems {
		if after(item) {
			page = append(page, item)
		}
	}

	slices.SortStableFunc(page, func(a, b *feesv1.LineItem) int {
		return cmp.Or(a.GetCreatedAt().AsTime().Compare(b.GetCreatedAt().AsTime()), cmp.Compare(a.GetId(), b.GetId()))
	})

	size := int(query.GetPageSize())
	more := len(page) > size

	if more {
		page = page[:size]
	}

	items := make([]*feesv1.LineItem, 0, len(page))
	for _, item := range page {
		items = append(items, proto.CloneOf(item))
	}

	return &workflowv1.LineItemsPage{LineItems: items, More: more}, nil
}

// lineItemResponse returns the line item and a copy of the bill as it stands, for an AddLineItem reply.
func (r *billRun) lineItemResponse(item *feesv1.LineItem) *feesv1.AddLineItemResponse {
	return &feesv1.AddLineItemResponse{LineItem: proto.CloneOf(item), Bill: proto.CloneOf(r.bill)}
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
