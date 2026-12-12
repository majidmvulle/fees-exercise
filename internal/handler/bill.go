// Package handler serves the Fees API. Writes go to the bill workflows; reads come from the stored bills, which hold
// every change a workflow has acknowledged.
package handler

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	feesv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/v1"
	workflowv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/workflow/v1"
	"github.com/majidmvulle/fees-exercise/internal/money"
	"github.com/majidmvulle/fees-exercise/internal/repository"
	"github.com/majidmvulle/fees-exercise/internal/workflow"
)

//go:generate go tool mockgen -source=bill.go -destination=mocks_bill_test.go -package=handler_test -mock_names=billWorkflows=MockBillWorkflows,billStore=MockBillStore

// Settings are the service settings the handler applies. They are read on every request, so a config change takes
// effect without a restart; a bill keeps the values it was created with.
type Settings struct {
	DefaultCloseGracePeriod time.Duration
	MaxLineItems            int32
	ChargeRetryWindow       time.Duration
	WorkflowTimeout         time.Duration
}

// billWorkflows starts and talks to bill workflows.
type billWorkflows interface {
	Initialise(ctx context.Context, input *workflowv1.BillWorkflowInput) (*workflowv1.InitialiseResult, error)
	AddLineItem(ctx context.Context, request *feesv1.AddLineItemRequest) (*feesv1.AddLineItemResponse, error)
	Close(ctx context.Context, billID string) error
}

// billStore reads stored bills.
type billStore interface {
	GetBill(ctx context.Context, billID string) (*feesv1.Bill, error)
	GetCurrentBill(ctx context.Context, customerID, currencyCode string, now time.Time) (*feesv1.Bill, error)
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

// NewBillHandler returns a BillHandler that writes through workflows, reads from store, applies the current settings
// and tells the time with now.
func NewBillHandler(
	workflows billWorkflows, store billStore, settings func() Settings, now func() time.Time,
) *BillHandler {
	return &BillHandler{workflows: workflows, store: store, settings: settings, now: now}
}

// CreateBill opens a bill, or returns the bill already open for the same customer, currency and period. A repeat of
// the request is answered with the existing bill; a request that conflicts with it is ALREADY_EXISTS.
func (h *BillHandler) CreateBill(
	ctx context.Context, request *feesv1.CreateBillRequest,
) (*feesv1.CreateBillResponse, error) {
	if !wholeMicroseconds(request.GetPeriodStartAt()) || !wholeMicroseconds(request.GetPeriodEndAt()) {
		// Storage keeps microseconds. A finer timestamp would be stored rounded, and a repeat of the request would no
		// longer match the stored bill.
		return nil, newError(connect.CodeInvalidArgument, ReasonInvalidPeriod,
			"period timestamps must be whole microseconds", nil)
	}

	settings := h.settings()
	wanted := h.newBill(request, settings)

	stored, err := h.store.GetBill(ctx, wanted.GetId())
	if err == nil {
		return existingBill(request, stored, wanted)
	}

	if !errors.Is(err, repository.ErrNotFound) {
		return nil, fromStore(ctx, wanted.GetId(), err)
	}

	ctx, cancel := context.WithTimeout(ctx, settings.WorkflowTimeout)
	defer cancel()

	result, err := h.workflows.Initialise(ctx, &workflowv1.BillWorkflowInput{
		Bill: wanted,
		Limits: &workflowv1.Limits{
			MaxLineItems:      settings.MaxLineItems,
			ChargeRetryWindow: durationpb.New(settings.ChargeRetryWindow),
		},
	})

	switch {
	case errors.Is(err, workflow.ErrNotRunning):
		// The bill's workflow finished after the read above: the bill exists and is closed.
		return h.storedBill(ctx, request, wanted)
	case err != nil:
		return nil, fromWorkflow(ctx, err)
	case result.GetCreated():
		return &feesv1.CreateBillResponse{Bill: result.GetBill()}, nil
	default:
		return existingBill(request, result.GetBill(), wanted)
	}
}

// GetBill returns a stored bill.
func (h *BillHandler) GetBill(ctx context.Context, request *feesv1.GetBillRequest) (*feesv1.GetBillResponse, error) {
	bill, err := h.store.GetBill(ctx, request.GetBillId())
	if err != nil {
		return nil, fromStore(ctx, request.GetBillId(), err)
	}

	return &feesv1.GetBillResponse{Bill: bill}, nil
}

// GetCurrentBill returns the customer's open bill in a currency whose period contains the current time.
func (h *BillHandler) GetCurrentBill(
	ctx context.Context, request *feesv1.GetCurrentBillRequest,
) (*feesv1.GetCurrentBillResponse, error) {
	bill, err := h.store.GetCurrentBill(ctx, request.GetCustomerId(), request.GetCurrencyCode(), h.now())
	if errors.Is(err, repository.ErrNotFound) {
		return nil, newError(connect.CodeNotFound, ReasonBillNotFound, "the customer has no open bill in that currency now",
			map[string]string{"customer_id": request.GetCustomerId(), "currency_code": request.GetCurrencyCode()})
	}

	if err != nil {
		return nil, fromStore(ctx, "", err)
	}

	return &feesv1.GetCurrentBillResponse{Bill: bill}, nil
}

// ListBills returns one page of stored bills.
func (h *BillHandler) ListBills(
	ctx context.Context, request *feesv1.ListBillsRequest,
) (*feesv1.ListBillsResponse, error) {
	response, err := h.store.ListBills(ctx, request)
	if err != nil {
		return nil, fromStore(ctx, "", err)
	}

	return response, nil
}

// AddLineItem adds a line item through the bill's workflow, which stores it before answering.
func (h *BillHandler) AddLineItem(
	ctx context.Context, request *feesv1.AddLineItemRequest,
) (*feesv1.AddLineItemResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, h.settings().WorkflowTimeout)
	defer cancel()

	response, err := h.workflows.AddLineItem(ctx, request)
	if errors.Is(err, workflow.ErrNotRunning) {
		return nil, h.notRunning(ctx, request.GetBillId(), billClosed(request.GetBillId()))
	}

	if err != nil {
		return nil, fromWorkflow(ctx, err)
	}

	return response, nil
}

// ListBillLineItems returns one page of a bill's stored line items.
func (h *BillHandler) ListBillLineItems(
	ctx context.Context, request *feesv1.ListBillLineItemsRequest,
) (*feesv1.ListBillLineItemsResponse, error) {
	response, err := h.store.ListBillLineItems(ctx, request)
	if err != nil {
		return nil, fromStore(ctx, request.GetBillId(), err)
	}

	return response, nil
}

// CloseBill asks the bill's workflow to close the bill, and returns once it has the request. Closing a bill that is
// already closed succeeds.
func (h *BillHandler) CloseBill(
	ctx context.Context, request *feesv1.CloseBillRequest,
) (*feesv1.CloseBillResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, h.settings().WorkflowTimeout)
	defer cancel()

	err := h.workflows.Close(ctx, request.GetBillId())
	if errors.Is(err, workflow.ErrNotRunning) {
		if err := h.notRunning(ctx, request.GetBillId(), nil); err != nil {
			return nil, err
		}

		return &feesv1.CloseBillResponse{}, nil
	}

	if err != nil {
		return nil, fromWorkflow(ctx, err)
	}

	return &feesv1.CloseBillResponse{}, nil
}

// newBill returns the bill the request asks for, before anything is stored.
func (h *BillHandler) newBill(request *feesv1.CreateBillRequest, settings Settings) *feesv1.Bill {
	customerID, currencyCode := request.GetCustomerId(), request.GetCurrencyCode()

	grace := request.GetCloseGracePeriod()
	if grace == nil {
		grace = durationpb.New(settings.DefaultCloseGracePeriod)
	}

	// The currency is one protovalidate already accepted, so a zero amount in it is always valid.
	total, _ := money.FromMinorUnits(0, request.GetCurrencyCode())

	return &feesv1.Bill{
		Id:               workflow.BillID(customerID, currencyCode, request.GetPeriodStartAt().AsTime()),
		CustomerId:       request.GetCustomerId(),
		CurrencyCode:     request.GetCurrencyCode(),
		Status:           feesv1.BillStatus_BILL_STATUS_OPEN,
		PeriodStartAt:    request.GetPeriodStartAt(),
		PeriodEndAt:      request.GetPeriodEndAt(),
		CloseGracePeriod: grace,
		Total:            total,
		CreatedAt:        timestamppb.New(h.now()),
	}
}

// storedBill answers CreateBill from the stored bill.
func (h *BillHandler) storedBill(
	ctx context.Context, request *feesv1.CreateBillRequest, wanted *feesv1.Bill,
) (*feesv1.CreateBillResponse, error) {
	stored, err := h.store.GetBill(ctx, wanted.GetId())
	if err != nil {
		return nil, fromStore(ctx, wanted.GetId(), err)
	}

	return existingBill(request, stored, wanted)
}

// notRunning explains, from the stored bill, why its workflow isn't running: the bill doesn't exist (NOT_FOUND), or
// it is closed, which is ifClosed (nil means that is fine).
func (h *BillHandler) notRunning(ctx context.Context, billID string, ifClosed *connect.Error) error {
	bill, err := h.store.GetBill(ctx, billID)
	if err != nil {
		return fromStore(ctx, billID, err)
	}

	if bill.GetStatus() != feesv1.BillStatus_BILL_STATUS_CLOSED {
		return internal(ctx, "open bill has no running workflow", errors.New(billID))
	}

	if ifClosed != nil {
		return ifClosed
	}

	return nil
}

// wholeMicroseconds reports whether t has no precision finer than a microsecond.
func wholeMicroseconds(t *timestamppb.Timestamp) bool {
	return t.GetNanos()%int32(time.Microsecond) == 0
}

// existingBill answers a CreateBill for a bill that already exists: with the bill if the request matches it, or
// ALREADY_EXISTS if it asks for a different period end or grace period. A request without a grace period matches any.
func existingBill(
	request *feesv1.CreateBillRequest, existing, wanted *feesv1.Bill,
) (*feesv1.CreateBillResponse, error) {
	sameEnd := proto.Equal(existing.GetPeriodEndAt(), wanted.GetPeriodEndAt())
	sameGrace := request.GetCloseGracePeriod() == nil ||
		proto.Equal(existing.GetCloseGracePeriod(), wanted.GetCloseGracePeriod())

	if !sameEnd || !sameGrace {
		return nil, newError(connect.CodeAlreadyExists, ReasonBillExists,
			"a different bill already exists for this customer, currency and period start",
			map[string]string{metadataBillID: existing.GetId()})
	}

	return &feesv1.CreateBillResponse{Bill: existing}, nil
}
