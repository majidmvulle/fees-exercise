// Package handler serves the Fees API. Writes go to the bill workflows. Reads go to Postgres first, which holds every
// bill whose workflow has finished, and then to the bill's workflow, which is the only copy of a bill until then.
package handler

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	storagev1 "github.com/majidmvulle/fees-exercise/gen/go/fees/storage/v1"
	feesv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/v1"
	workflowv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/workflow/v1"
	"github.com/majidmvulle/fees-exercise/internal/money"
	"github.com/majidmvulle/fees-exercise/internal/pagetoken"
	"github.com/majidmvulle/fees-exercise/internal/repository"
	"github.com/majidmvulle/fees-exercise/internal/workflow"
)

//go:generate go tool mockgen -source=bill.go -destination=mocks_bill_test.go -package=handler_test -mock_names=billWorkflows=MockBillWorkflows,billStore=MockBillStore

const (
	// billingMonthLayout parses CreateBillRequest.billing_month. It has no zone, so the month is read in UTC.
	billingMonthLayout = "2006-01"
	// maxCloseGracePeriod is the longest grace period CreateBillRequest accepts, so the furthest a bill can accept fees
	// past its month's end.
	maxCloseGracePeriod = 7 * 24 * time.Hour
	// defaultPageSize is the page size of a list request that sets none.
	defaultPageSize = 50
)

// Settings are the service settings the handler applies. They are read on every request, so a config change takes
// effect without a restart; a bill keeps the values it was created with.
type Settings struct {
	DefaultCloseGracePeriod time.Duration
	MaxLineItems            int32
	WorkflowTimeout         time.Duration
}

// billWorkflows starts, talks to and reads bill workflows. Reads of a workflow that has finished fail with
// workflow.ErrNotRunning.
type billWorkflows interface {
	Initialise(ctx context.Context, input *workflowv1.BillWorkflowInput) (*workflowv1.InitialiseResult, error)
	AddLineItem(ctx context.Context, request *feesv1.AddLineItemRequest) (*feesv1.AddLineItemResponse, error)
	Close(ctx context.Context, billID string) error
	Bill(ctx context.Context, billID string) (*feesv1.Bill, error)
	Describe(ctx context.Context, billID string) (*feesv1.Bill, error)
	ListLineItems(
		ctx context.Context, request *feesv1.ListBillLineItemsRequest, pageSize int32,
	) (*feesv1.ListBillLineItemsResponse, error)
	ListRunningBills(
		ctx context.Context, request *feesv1.ListBillsRequest, pageToken []byte, pageSize int32,
	) ([]*feesv1.Bill, []byte, error)
}

// billStore reads finished bills. A bill or line item it doesn't hold is repository.ErrNotFound.
type billStore interface {
	GetBill(ctx context.Context, billID string) (*feesv1.Bill, error)
	GetLineItem(ctx context.Context, billID, idempotencyKey string) (*feesv1.LineItem, error)
	ListBills(ctx context.Context, request *feesv1.ListBillsRequest) (*feesv1.ListBillsResponse, error)
	ListBillLineItems(
		ctx context.Context, request *feesv1.ListBillLineItemsRequest,
	) (*feesv1.ListBillLineItemsResponse, error)
}

// BillHandler serves fees.v1.BillService.
type BillHandler struct {
	workflows billWorkflows
	store     billStore
	settings  func() Settings
	now       func() time.Time
}

// NewBillHandler returns a BillHandler that writes through workflows, reads from store and workflows, applies the
// current settings and tells the time with now.
func NewBillHandler(
	workflows billWorkflows, store billStore, settings func() Settings, now func() time.Time,
) *BillHandler {
	return &BillHandler{workflows: workflows, store: store, settings: settings, now: now}
}

// CreateBill opens a customer's bill for a calendar month, or returns the bill already open for the same customer
// and month. A repeat of the request is answered with the existing bill; a request that conflicts with it
// is ALREADY_EXISTS.
func (h *BillHandler) CreateBill(
	ctx context.Context, request *feesv1.CreateBillRequest,
) (*feesv1.CreateBillResponse, error) {
	periodStart, err := time.Parse(billingMonthLayout, request.GetBillingMonth())
	if err != nil {
		// Unreachable past protovalidate's pattern; kept so a bad month is never billed as year 1.
		return nil, newError(connect.CodeInvalidArgument, ReasonInvalidPeriod, "billing_month must be YYYY-MM", nil)
	}

	settings := h.settings()
	wanted := h.newBill(request, periodStart, settings)

	ctx, cancel := context.WithTimeout(ctx, settings.WorkflowTimeout)
	defer cancel()

	stored, err := h.store.GetBill(ctx, wanted.GetId())
	if err == nil {
		return existingBill(request, stored, wanted)
	}

	if !errors.Is(err, repository.ErrNotFound) {
		return nil, fromRead(ctx, wanted.GetId(), err)
	}

	// A bill whose close time has passed would close the moment it opened, without ever accepting a fee. Checked only
	// for a new bill, so repeating the request for a month already billed still returns its bill, which may still be
	// held by its workflow while it is charged.
	closeAt := wanted.GetPeriodEndAt().AsTime().Add(wanted.GetCloseGracePeriod().AsDuration())
	if !closeAt.After(h.now()) {
		return h.closedMonth(ctx, request, wanted)
	}

	result, err := h.workflows.Initialise(ctx, &workflowv1.BillWorkflowInput{
		Bill:   wanted,
		Limits: workflow.LimitsWithDefaults(&workflowv1.Limits{MaxLineItems: settings.MaxLineItems}),
	})

	switch {
	case errors.Is(err, workflow.ErrNotRunning):
		// The bill's workflow finished after the read above: the bill exists and is closed.
		return h.storedBill(ctx, request, wanted)
	case err != nil:
		return nil, fromWorkflow(ctx, err)
	}

	// Checked even when this call created the workflow: a concurrent create for the same month may have started it
	// with another currency, and its Initialise may have reached the workflow after this one.
	response, err := existingBill(request, result.GetBill(), wanted)
	if err == nil && result.GetCreated() {
		setLocation(ctx, result.GetBill().GetId())
	}

	return response, err
}

// GetBill returns a bill, finished or not.
func (h *BillHandler) GetBill(ctx context.Context, request *feesv1.GetBillRequest) (*feesv1.GetBillResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, h.settings().WorkflowTimeout)
	defer cancel()

	bill, err := h.bill(ctx, request.GetBillId())
	if err != nil {
		return nil, fromRead(ctx, request.GetBillId(), err)
	}

	return &feesv1.GetBillResponse{Bill: bill}, nil
}

// GetCurrentBill returns the customer's open bill that accepts fees now. Open bills are held only by their workflows,
// and a bill's ID follows from its customer and month, so it asks the workflows of the months that can still accept
// fees, latest first: this month's, then earlier ones while their grace period can still be running.
func (h *BillHandler) GetCurrentBill(
	ctx context.Context, request *feesv1.GetCurrentBillRequest,
) (*feesv1.GetCurrentBillResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, h.settings().WorkflowTimeout)
	defer cancel()

	now := h.now().UTC()
	maxGrace := max(maxCloseGracePeriod, h.settings().DefaultCloseGracePeriod)
	thisMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)

	// A month's bill can accept fees until its end plus the longest grace period.
	for month := thisMonth; month.AddDate(0, 1, 0).Add(maxGrace).After(now); month = month.AddDate(0, -1, 0) {
		bill, err := h.workflows.Bill(ctx, workflow.BillID(request.GetCustomerId(), month))
		if errors.Is(err, workflow.ErrNotRunning) {
			continue
		}

		if err != nil {
			return nil, fromRead(ctx, "", err)
		}

		if acceptsFees(bill, now) {
			return &feesv1.GetCurrentBillResponse{Bill: bill}, nil
		}
	}

	return nil, newError(connect.CodeNotFound, ReasonBillNotFound, "the customer has no open bill now",
		map[string]string{"customer_id": request.GetCustomerId()})
}

// ListBills returns one page of bills: first those whose workflows are running, read from Temporal's visibility, then
// the finished ones, read from Postgres. A page token says which part a listing has reached.
func (h *BillHandler) ListBills(
	ctx context.Context, request *feesv1.ListBillsRequest,
) (*feesv1.ListBillsResponse, error) {
	token, err := pagetoken.Decode(request.GetPageToken(), pagetoken.ForBills(request))
	if err != nil {
		return nil, fromRead(ctx, "", err)
	}

	if token != nil && len(token.GetRunningPageToken()) == 0 {
		return h.listStoredBills(ctx, request, request.GetPageToken(), request.GetPageSize())
	}

	ctx, cancel := context.WithTimeout(ctx, h.settings().WorkflowTimeout)
	defer cancel()

	pageSize := pageSizeOrDefault(request.GetPageSize())

	running, next, err := h.workflows.ListRunningBills(ctx, request, token.GetRunningPageToken(), pageSize)
	if err != nil {
		return nil, fromRead(ctx, "", err)
	}

	response := &feesv1.ListBillsResponse{Bills: running}

	switch {
	case len(next) > 0:
		response.NextPageToken = pagetoken.Encode(&storagev1.PageToken{
			FilterDigest: pagetoken.ForBills(request), RunningPageToken: next,
		})
	case request.GetStatus() == feesv1.BillStatus_BILL_STATUS_OPEN:
		// Only running workflows hold open bills.
	case int32(len(running)) < pageSize:
		stored, err := h.listStoredBills(ctx, request, "", pageSize-int32(len(running)))
		if err != nil {
			return nil, err
		}

		response.Bills = append(response.Bills, stored.GetBills()...)
		response.NextPageToken = stored.GetNextPageToken()
	default:
		response.NextPageToken = pagetoken.Encode(&storagev1.PageToken{
			FilterDigest: pagetoken.ForBills(request), Stored: true,
		})
	}

	return response, nil
}

// AddLineItem adds a line item through the bill's workflow, which holds it durably in its history before answering.
// Once the workflow has finished, a retry of a line item the bill holds is answered from Postgres.
func (h *BillHandler) AddLineItem(
	ctx context.Context, request *feesv1.AddLineItemRequest,
) (*feesv1.AddLineItemResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, h.settings().WorkflowTimeout)
	defer cancel()

	response, err := h.workflows.AddLineItem(ctx, request)
	if errors.Is(err, workflow.ErrNotRunning) {
		return h.storedLineItem(ctx, request)
	}

	if err != nil {
		return nil, fromWorkflow(ctx, err)
	}

	return response, nil
}

// ListBillLineItems returns one page of a bill's line items, from Postgres once the bill is finished and from its
// workflow before. Both issue the same page tokens, so a listing carries on when the bill moves between them.
func (h *BillHandler) ListBillLineItems(
	ctx context.Context, request *feesv1.ListBillLineItemsRequest,
) (*feesv1.ListBillLineItemsResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, h.settings().WorkflowTimeout)
	defer cancel()

	response, err := h.store.ListBillLineItems(ctx, request)
	if errors.Is(err, repository.ErrNotFound) {
		response, err = h.workflows.ListLineItems(ctx, request, pageSizeOrDefault(request.GetPageSize()))
		if errors.Is(err, workflow.ErrNotRunning) {
			// The workflow may have finished, storing the bill, since Postgres was read.
			response, err = h.store.ListBillLineItems(ctx, request)
		}
	}

	if err != nil {
		return nil, fromRead(ctx, request.GetBillId(), err)
	}

	return response, nil
}

// CloseBill asks the bill's workflow to close the bill, and returns once it has the request. A bill closes before its
// month ends only when the request says close_early; closing a bill that is already closed succeeds.
func (h *BillHandler) CloseBill(
	ctx context.Context, request *feesv1.CloseBillRequest,
) (*feesv1.CloseBillResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, h.settings().WorkflowTimeout)
	defer cancel()

	bill, err := h.workflows.Describe(ctx, request.GetBillId())
	if err == nil {
		if !request.GetCloseEarly() && h.now().Before(bill.GetPeriodEndAt().AsTime()) {
			return nil, periodNotEnded(request.GetBillId())
		}

		err = h.workflows.Close(ctx, request.GetBillId())
	}

	if errors.Is(err, workflow.ErrNotRunning) {
		if err := h.notRunning(ctx, request.GetBillId()); err != nil {
			return nil, err
		}

		return &feesv1.CloseBillResponse{}, nil
	}

	if err != nil {
		return nil, fromWorkflow(ctx, err)
	}

	return &feesv1.CloseBillResponse{}, nil
}

// newBill returns the bill the request asks for, for the month starting at periodStart, before anything is stored.
func (h *BillHandler) newBill(
	request *feesv1.CreateBillRequest, periodStart time.Time, settings Settings,
) *feesv1.Bill {
	grace := request.GetCloseGracePeriod()
	if grace == nil {
		grace = durationpb.New(settings.DefaultCloseGracePeriod)
	}

	// The currency is one protovalidate already accepted, so a zero amount in it is always valid.
	total, _ := money.FromMinorUnits(0, request.GetCurrencyCode())

	return &feesv1.Bill{
		Id:               workflow.BillID(request.GetCustomerId(), periodStart),
		CustomerId:       request.GetCustomerId(),
		CurrencyCode:     request.GetCurrencyCode(),
		Status:           feesv1.BillStatus_BILL_STATUS_OPEN,
		PeriodStartAt:    timestamppb.New(periodStart),
		PeriodEndAt:      timestamppb.New(periodStart.AddDate(0, 1, 0)),
		CloseGracePeriod: grace,
		Total:            total,
		CreatedAt:        timestamppb.New(h.now()),
	}
}

// setLocation points the response at the bill it created, so REST answers 201 Created with a Location; a repeated
// create, which returns the existing bill, sets none and stays 200.
func setLocation(ctx context.Context, billID string) {
	if info, ok := connect.CallInfoForServerContext(ctx); ok {
		info.ResponseHeader().Set("Location", "/v1/bills/"+billID)
	}
}

// storedBill answers CreateBill from the stored bill.
func (h *BillHandler) storedBill(
	ctx context.Context, request *feesv1.CreateBillRequest, wanted *feesv1.Bill,
) (*feesv1.CreateBillResponse, error) {
	stored, err := h.store.GetBill(ctx, wanted.GetId())
	if err != nil {
		return nil, fromRead(ctx, wanted.GetId(), err)
	}

	return existingBill(request, stored, wanted)
}

// closedMonth answers CreateBill for a month whose close time has passed: with its bill if it has one, or
// INVALID_ARGUMENT.
func (h *BillHandler) closedMonth(
	ctx context.Context, request *feesv1.CreateBillRequest, wanted *feesv1.Bill,
) (*feesv1.CreateBillResponse, error) {
	existing, err := h.bill(ctx, wanted.GetId())
	if errors.Is(err, repository.ErrNotFound) {
		return nil, newError(connect.CodeInvalidArgument, ReasonInvalidPeriod,
			"the billing month and its grace period are over", nil)
	}

	if err != nil {
		return nil, fromRead(ctx, wanted.GetId(), err)
	}

	return existingBill(request, existing, wanted)
}

// bill returns a bill from where it is now: Postgres once its workflow has finished, the workflow before. A bill in
// neither is repository.ErrNotFound.
func (h *BillHandler) bill(ctx context.Context, billID string) (*feesv1.Bill, error) {
	stored, err := h.store.GetBill(ctx, billID)
	if !errors.Is(err, repository.ErrNotFound) {
		return stored, err
	}

	running, err := h.workflows.Bill(ctx, billID)
	if errors.Is(err, workflow.ErrNotRunning) {
		// The workflow may have finished, storing the bill, since Postgres was read.
		return h.store.GetBill(ctx, billID)
	}

	return running, err
}

// listStoredBills returns one page of finished bills matching the request's filters, continuing from pageToken: one
// the store issued, one marking the start of the stored part, or none.
func (h *BillHandler) listStoredBills(
	ctx context.Context, request *feesv1.ListBillsRequest, pageToken string, pageSize int32,
) (*feesv1.ListBillsResponse, error) {
	stored := proto.CloneOf(request)
	stored.PageToken = pageToken
	stored.PageSize = pageSize

	response, err := h.store.ListBills(ctx, stored)
	if err != nil {
		return nil, fromRead(ctx, "", err)
	}

	return response, nil
}

// notRunning explains, from Postgres, why a bill's workflow isn't running: the bill doesn't exist (NOT_FOUND), or it
// is finished and stored (nil).
func (h *BillHandler) notRunning(ctx context.Context, billID string) error {
	if _, err := h.store.GetBill(ctx, billID); err != nil {
		return fromRead(ctx, billID, err)
	}

	return nil
}

// storedLineItem answers an AddLineItem for a bill whose workflow has finished, which has stored the bill. A retry of a
// line item the bill holds gets the line item and the bill, as the first attempt did, even if that attempt's answer
// was lost; the same key with a different description or amount is IDEMPOTENCY_KEY_REUSED, and a new key is
// BILL_CLOSED. Without the lookup a client retrying an add whose answer was lost would be told BILL_CLOSED and could
// book the fee again on another bill, charging it twice.
func (h *BillHandler) storedLineItem(
	ctx context.Context, request *feesv1.AddLineItemRequest,
) (*feesv1.AddLineItemResponse, error) {
	bill, err := h.store.GetBill(ctx, request.GetBillId())
	if err != nil {
		return nil, fromRead(ctx, request.GetBillId(), err)
	}

	item, err := h.store.GetLineItem(ctx, request.GetBillId(), request.GetIdempotencyKey())
	if errors.Is(err, repository.ErrNotFound) {
		return nil, billClosed(request.GetBillId())
	}

	if err != nil {
		return nil, fromRead(ctx, request.GetBillId(), err)
	}

	if !sameLineItem(item, request) {
		return nil, idempotencyKeyReused(request.GetBillId())
	}

	return &feesv1.AddLineItemResponse{LineItem: item, Bill: bill}, nil
}

// sameLineItem reports whether request asks for the line item already stored: the same description and the same
// amount as submitted, compared by value so that two encodings of one amount match.
func sameLineItem(stored *feesv1.LineItem, request *feesv1.AddLineItemRequest) bool {
	original, requested := stored.GetOriginalAmount(), request.GetAmount()

	sameCurrency := original.GetCurrencyCode() == requested.GetCurrencyCode()
	if stored.GetDescription() != request.GetDescription() || !sameCurrency {
		return false
	}

	originalMinor, err := money.MinorUnits(original)
	if err != nil {
		return false
	}

	requestedMinor, err := money.MinorUnits(requested)

	return err == nil && originalMinor == requestedMinor
}

// existingBill answers a CreateBill for a bill that already exists: with the bill if the request matches it, or
// ALREADY_EXISTS if it asks for a different currency or grace period. A request without a grace period matches any.
func existingBill(
	request *feesv1.CreateBillRequest, existing, wanted *feesv1.Bill,
) (*feesv1.CreateBillResponse, error) {
	if existing.GetCurrencyCode() != wanted.GetCurrencyCode() {
		return nil, newError(connect.CodeAlreadyExists, ReasonBillExists,
			"the customer's bill for this month is already in another currency",
			map[string]string{metadataBillID: existing.GetId(), "currency_code": existing.GetCurrencyCode()})
	}

	sameGrace := request.GetCloseGracePeriod() == nil ||
		proto.Equal(existing.GetCloseGracePeriod(), wanted.GetCloseGracePeriod())

	if !sameGrace {
		return nil, newError(connect.CodeAlreadyExists, ReasonBillExists,
			"the customer's bill for this month already has another grace period",
			map[string]string{metadataBillID: existing.GetId()})
	}

	return &feesv1.CreateBillResponse{Bill: existing}, nil
}

// acceptsFees reports whether a bill takes fees at now: it is open, its period has started, and its grace period after
// the period's end has not run out.
func acceptsFees(bill *feesv1.Bill, now time.Time) bool {
	closeAt := bill.GetPeriodEndAt().AsTime().Add(bill.GetCloseGracePeriod().AsDuration())

	return bill.GetStatus() == feesv1.BillStatus_BILL_STATUS_OPEN &&
		!now.Before(bill.GetPeriodStartAt().AsTime()) && now.Before(closeAt)
}

// pageSizeOrDefault returns the requested page size, or the default when none was given.
func pageSizeOrDefault(requested int32) int32 {
	if requested <= 0 {
		return defaultPageSize
	}

	return requested
}
