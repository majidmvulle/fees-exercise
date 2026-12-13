package handler_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"go.temporal.io/sdk/temporal"
	"go.uber.org/mock/gomock"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	moneypb "google.golang.org/genproto/googleapis/type/money"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	feesv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/v1"
	workflowv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/workflow/v1"
	"github.com/majidmvulle/fees-exercise/internal/handler"
	"github.com/majidmvulle/fees-exercise/internal/money"
	"github.com/majidmvulle/fees-exercise/internal/repository"
	"github.com/majidmvulle/fees-exercise/internal/server"
	"github.com/majidmvulle/fees-exercise/internal/workflow"
)

const (
	customerID = "cust_42"
	usd        = "USD"
)

var (
	now         = time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	periodStart = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	periodEnd   = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	billID      = workflow.BillID(customerID, periodStart)
	settings    = handler.Settings{
		DefaultCloseGracePeriod: 24 * time.Hour,
		MaxLineItems:            100,
		ChargeRetryWindow:       time.Minute,
		WorkflowTimeout:         5 * time.Second,
	}
)

// handlerTest is a BillHandler with mocked workflows and store.
type handlerTest struct {
	handler   *handler.BillHandler
	workflows *MockBillWorkflows
	store     *MockBillStore
}

func TestCreateBill_StartsTheWorkflowWithTheDefaultsApplied(t *testing.T) {
	t.Parallel()

	ht := newHandlerTest(t)
	created := openBill(t)

	ht.store.EXPECT().GetBill(gomock.Any(), billID).Return(nil, repository.ErrNotFound)
	ht.workflows.EXPECT().Initialise(gomock.Any(), protoEq(&workflowv1.BillWorkflowInput{
		Bill:   created,
		Limits: &workflowv1.Limits{MaxLineItems: 100, ChargeRetryWindow: durationpb.New(time.Minute)},
	})).Return(&workflowv1.InitialiseResult{Bill: created, Created: true}, nil)

	response, err := ht.handler.CreateBill(t.Context(), createRequest(nil))
	if err != nil {
		t.Fatalf("CreateBill: %v", err)
	}

	assertProtoEqual(t, created, response.GetBill())
}

func TestCreateBill_OverRESTIsCreatedOnlyWhenItCreates(t *testing.T) {
	t.Parallel()

	ht := newHandlerTest(t)
	created := openBill(t)

	gomock.InOrder(
		ht.store.EXPECT().GetBill(gomock.Any(), billID).Return(nil, repository.ErrNotFound),
		ht.store.EXPECT().GetBill(gomock.Any(), billID).Return(created, nil),
	)
	ht.workflows.EXPECT().Initialise(gomock.Any(), gomock.Any()).
		Return(&workflowv1.InitialiseResult{Bill: created, Created: true}, nil)

	mux, err := server.NewMux(ht.handler)
	if err != nil {
		t.Fatalf("NewMux: %v", err)
	}

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	for _, want := range []struct {
		status   int
		location string
	}{
		{status: http.StatusCreated, location: "/v1/bills/" + billID},
		{status: http.StatusOK}, // The repeat returns the bill it already created.
	} {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
			srv.URL+"/v1/customers/"+customerID+"/bills",
			strings.NewReader(`{"currencyCode":"USD","billingMonth":"2026-12"}`))
		if err != nil {
			t.Fatalf("building request: %v", err)
		}

		request.Header.Set("Content-Type", "application/json")

		response, err := srv.Client().Do(request)
		if err != nil {
			t.Fatalf("POST: %v", err)
		}

		_ = response.Body.Close()

		if response.StatusCode != want.status || response.Header.Get("Location") != want.location {
			t.Errorf("CreateBill over REST = %d with Location %q, want %d with %q", response.StatusCode,
				response.Header.Get("Location"), want.status, want.location)
		}
	}
}

func TestCreateBill_ARepeatReturnsTheStoredBill(t *testing.T) {
	t.Parallel()

	ht := newHandlerTest(t)
	stored := openBill(t)

	ht.store.EXPECT().GetBill(gomock.Any(), billID).Return(stored, nil)

	response, err := ht.handler.CreateBill(t.Context(), createRequest(durationpb.New(24*time.Hour)))
	if err != nil {
		t.Fatalf("CreateBill: %v", err)
	}

	assertProtoEqual(t, stored, response.GetBill())
}

func TestCreateBill_AConflictingRequestIsAlreadyExists(t *testing.T) {
	t.Parallel()

	otherCurrency := createRequest(nil)
	otherCurrency.CurrencyCode = "GEL"

	for name, request := range map[string]*feesv1.CreateBillRequest{
		"other grace period": createRequest(durationpb.New(time.Hour)),
		"other currency":     otherCurrency,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ht := newHandlerTest(t)
			ht.store.EXPECT().GetBill(gomock.Any(), billID).Return(openBill(t), nil)

			_, err := ht.handler.CreateBill(t.Context(), request)
			assertError(t, err, connect.CodeAlreadyExists, handler.ReasonBillExists)
		})
	}
}

func TestCreateBill_DerivesThePeriodFromTheMonthInUTC(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		month      string
		start, end time.Time
	}{
		"31-day month":          {"2027-01", date(2027, 1), date(2027, 2)},
		"February":              {"2027-02", date(2027, 2), date(2027, 3)},
		"February in leap year": {"2028-02", date(2028, 2), date(2028, 3)},
		"December into January": {"2027-12", date(2027, 12), date(2028, 1)},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ht := newHandlerTest(t)
			id := workflow.BillID(customerID, test.start)
			ht.store.EXPECT().GetBill(gomock.Any(), id).Return(nil, repository.ErrNotFound)
			ht.workflows.EXPECT().Initialise(gomock.Any(), gomock.Any()).DoAndReturn(
				func(_ context.Context, input *workflowv1.BillWorkflowInput) (*workflowv1.InitialiseResult, error) {
					return &workflowv1.InitialiseResult{Bill: input.GetBill(), Created: true}, nil
				})

			request := createRequest(nil)
			request.BillingMonth = test.month

			response, err := ht.handler.CreateBill(t.Context(), request)
			if err != nil {
				t.Fatalf("CreateBill: %v", err)
			}

			bill := response.GetBill()
			start, end := bill.GetPeriodStartAt().AsTime(), bill.GetPeriodEndAt().AsTime()

			if bill.GetId() != id || !start.Equal(test.start) || !end.Equal(test.end) {
				t.Errorf("bill %s covers [%s, %s), want %s covering [%s, %s)",
					bill.GetId(), start, end, id, test.start, test.end)
			}
		})
	}
}

func TestCreateBill_RejectsAMonthWhoseGracePeriodIsOver(t *testing.T) {
	t.Parallel()

	// now is 2026-12-13: November ended on the 1st, and its 24-hour grace period on the 2nd.
	request := createRequest(nil)
	request.BillingMonth = "2026-11"
	november := workflow.BillID(customerID, date(2026, 11))

	t.Run("new bill", func(t *testing.T) {
		t.Parallel()

		ht := newHandlerTest(t)
		ht.store.EXPECT().GetBill(gomock.Any(), november).Return(nil, repository.ErrNotFound)

		_, err := ht.handler.CreateBill(t.Context(), proto.CloneOf(request))
		assertError(t, err, connect.CodeInvalidArgument, handler.ReasonInvalidPeriod)
	})

	t.Run("repeat for a bill that exists", func(t *testing.T) {
		t.Parallel()

		stored := openBill(t)
		stored.Id = november

		ht := newHandlerTest(t)
		ht.store.EXPECT().GetBill(gomock.Any(), november).Return(stored, nil)

		if _, err := ht.handler.CreateBill(t.Context(), proto.CloneOf(request)); err != nil {
			t.Fatalf("CreateBill: %v", err)
		}
	})
}

func TestCreateBill_ARaceWithAnotherCreateIsResolvedByTheWorkflow(t *testing.T) {
	t.Parallel()

	ht := newHandlerTest(t)
	other := openBill(t)
	other.CloseGracePeriod = durationpb.New(time.Hour)

	ht.store.EXPECT().GetBill(gomock.Any(), billID).Return(nil, repository.ErrNotFound)
	ht.workflows.EXPECT().Initialise(gomock.Any(), gomock.Any()).
		Return(&workflowv1.InitialiseResult{Bill: other, Created: false}, nil)

	_, err := ht.handler.CreateBill(t.Context(), createRequest(durationpb.New(24*time.Hour)))
	assertError(t, err, connect.CodeAlreadyExists, handler.ReasonBillExists)
}

func TestCreateBill_AFinishedWorkflowIsAnsweredFromStorage(t *testing.T) {
	t.Parallel()

	ht := newHandlerTest(t)
	closed := closedBill(t)

	gomock.InOrder(
		ht.store.EXPECT().GetBill(gomock.Any(), billID).Return(nil, repository.ErrNotFound),
		ht.workflows.EXPECT().Initialise(gomock.Any(), gomock.Any()).Return(nil, notRunning()),
		ht.store.EXPECT().GetBill(gomock.Any(), billID).Return(closed, nil),
	)

	response, err := ht.handler.CreateBill(t.Context(), createRequest(nil))
	if err != nil {
		t.Fatalf("CreateBill: %v", err)
	}

	assertProtoEqual(t, closed, response.GetBill())
}

func TestAddLineItem_ReturnsTheWorkflowsAnswer(t *testing.T) {
	t.Parallel()

	ht := newHandlerTest(t)
	request := addRequest()
	want := &feesv1.AddLineItemResponse{Bill: openBill(t)}

	ht.workflows.EXPECT().AddLineItem(gomock.Any(), protoEq(request)).DoAndReturn(
		func(ctx context.Context, _ *feesv1.AddLineItemRequest) (*feesv1.AddLineItemResponse, error) {
			if _, hasDeadline := ctx.Deadline(); !hasDeadline {
				t.Error("AddLineItem ran without a deadline")
			}

			return want, nil
		})

	response, err := ht.handler.AddLineItem(t.Context(), request)
	if err != nil {
		t.Fatalf("AddLineItem: %v", err)
	}

	assertProtoEqual(t, want, response)
}

func TestAddLineItem_MapsWorkflowErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		err        error
		wantCode   connect.Code
		wantReason string
	}{
		{rejection(workflow.ErrorTypeBillNotReady), connect.CodeUnavailable, handler.ReasonBillNotReady},
		{rejection(workflow.ErrorTypeBillClosed), connect.CodeFailedPrecondition, handler.ReasonBillClosed},
		{rejection(workflow.ErrorTypePeriodNotStarted), connect.CodeFailedPrecondition, handler.ReasonPeriodNotStarted},
		{rejection(workflow.ErrorTypeInvalidLineItem), connect.CodeInvalidArgument, handler.ReasonInvalidLineItem},
		{
			rejection(workflow.ErrorTypeIdempotencyKeyReused), connect.CodeAlreadyExists,
			handler.ReasonIdempotencyKeyReused,
		},
		{rejection(workflow.ErrorTypeTooManyLineItems), connect.CodeResourceExhausted, handler.ReasonTooManyLineItems},
		{
			rejection(workflow.ErrorTypeStorageUnavailable), connect.CodeUnavailable,
			handler.ReasonStorageUnavailable,
		},
		{
			rejection(workflow.ErrorTypeExchangeRateUnavailable), connect.CodeUnavailable,
			handler.ReasonExchangeRateUnavailable,
		},
		{
			fmt.Errorf("%w: no worker", workflow.ErrUnavailable), connect.CodeUnavailable,
			handler.ReasonWorkflowUnavailable,
		},
		{errors.New("something unexpected"), connect.CodeInternal, ""},
	}

	for _, tt := range tests {
		t.Run(tt.err.Error(), func(t *testing.T) {
			t.Parallel()

			ht := newHandlerTest(t)
			ht.workflows.EXPECT().AddLineItem(gomock.Any(), gomock.Any()).Return(nil, tt.err)

			_, err := ht.handler.AddLineItem(t.Context(), addRequest())
			assertError(t, err, tt.wantCode, tt.wantReason)
		})
	}
}

func TestAddLineItem_ExplainsAWorkflowThatIsNotRunning(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		stored     *feesv1.Bill
		storeErr   error
		wantCode   connect.Code
		wantReason string
	}{
		{"closed bill", closedBill(t), nil, connect.CodeFailedPrecondition, handler.ReasonBillClosed},
		{"no such bill", nil, repository.ErrNotFound, connect.CodeNotFound, handler.ReasonBillNotFound},
		{"open bill without a workflow", openBill(t), nil, connect.CodeInternal, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ht := newHandlerTest(t)
			ht.workflows.EXPECT().AddLineItem(gomock.Any(), gomock.Any()).Return(nil, notRunning())
			ht.store.EXPECT().GetBill(gomock.Any(), billID).Return(tt.stored, tt.storeErr)

			_, err := ht.handler.AddLineItem(t.Context(), addRequest())
			assertError(t, err, tt.wantCode, tt.wantReason)
		})
	}
}

func TestCloseBill(t *testing.T) {
	t.Parallel()

	ht := newHandlerTest(t)
	ht.workflows.EXPECT().Close(gomock.Any(), billID).Return(nil)

	if _, err := ht.handler.CloseBill(t.Context(), &feesv1.CloseBillRequest{BillId: billID}); err != nil {
		t.Errorf("CloseBill: %v", err)
	}
}

func TestCloseBill_OfAClosedBillSucceeds(t *testing.T) {
	t.Parallel()

	ht := newHandlerTest(t)
	ht.workflows.EXPECT().Close(gomock.Any(), billID).Return(notRunning())
	ht.store.EXPECT().GetBill(gomock.Any(), billID).Return(closedBill(t), nil)

	if _, err := ht.handler.CloseBill(t.Context(), &feesv1.CloseBillRequest{BillId: billID}); err != nil {
		t.Errorf("CloseBill: %v", err)
	}
}

func TestCloseBill_OfAMissingBillIsNotFound(t *testing.T) {
	t.Parallel()

	ht := newHandlerTest(t)
	ht.workflows.EXPECT().Close(gomock.Any(), billID).Return(notRunning())
	ht.store.EXPECT().GetBill(gomock.Any(), billID).Return(nil, repository.ErrNotFound)

	_, err := ht.handler.CloseBill(t.Context(), &feesv1.CloseBillRequest{BillId: billID})
	assertError(t, err, connect.CodeNotFound, handler.ReasonBillNotFound)
}

func TestReads_ComeFromTheStore(t *testing.T) {
	t.Parallel()

	ht := newHandlerTest(t)
	bill := openBill(t)
	ctx := t.Context()

	ht.store.EXPECT().GetBill(gomock.Any(), billID).Return(bill, nil)
	ht.store.EXPECT().GetCurrentBill(gomock.Any(), customerID, now).Return(bill, nil)
	ht.store.EXPECT().ListBills(gomock.Any(), gomock.Any()).
		Return(&feesv1.ListBillsResponse{Bills: []*feesv1.Bill{bill}}, nil)
	ht.store.EXPECT().ListBillLineItems(gomock.Any(), gomock.Any()).Return(&feesv1.ListBillLineItemsResponse{}, nil)

	got, err := ht.handler.GetBill(ctx, &feesv1.GetBillRequest{BillId: billID})
	if err != nil || !proto.Equal(got.GetBill(), bill) {
		t.Errorf("GetBill = %v, %v", got, err)
	}

	currentRequest := &feesv1.GetCurrentBillRequest{CustomerId: customerID}

	current, err := ht.handler.GetCurrentBill(ctx, currentRequest)
	if err != nil || !proto.Equal(current.GetBill(), bill) {
		t.Errorf("GetCurrentBill = %v, %v", current, err)
	}

	if list, err := ht.handler.ListBills(ctx, &feesv1.ListBillsRequest{}); err != nil || len(list.GetBills()) != 1 {
		t.Errorf("ListBills = %v, %v", list, err)
	}

	if _, err := ht.handler.ListBillLineItems(ctx, &feesv1.ListBillLineItemsRequest{BillId: billID}); err != nil {
		t.Errorf("ListBillLineItems: %v", err)
	}
}

func TestReads_MapStoreErrors(t *testing.T) {
	t.Parallel()

	ht := newHandlerTest(t)
	ctx := t.Context()

	ht.store.EXPECT().GetBill(gomock.Any(), billID).Return(nil, repository.ErrNotFound)
	ht.store.EXPECT().GetCurrentBill(gomock.Any(), customerID, now).Return(nil, repository.ErrNotFound)
	ht.store.EXPECT().ListBills(gomock.Any(), gomock.Any()).Return(nil, repository.ErrInvalidPageToken)
	ht.store.EXPECT().ListBillLineItems(gomock.Any(), gomock.Any()).Return(nil, errors.New("connection reset"))

	_, err := ht.handler.GetBill(ctx, &feesv1.GetBillRequest{BillId: billID})
	assertError(t, err, connect.CodeNotFound, handler.ReasonBillNotFound)

	currentRequest := &feesv1.GetCurrentBillRequest{CustomerId: customerID}

	_, err = ht.handler.GetCurrentBill(ctx, currentRequest)
	assertError(t, err, connect.CodeNotFound, handler.ReasonBillNotFound)

	_, err = ht.handler.ListBills(ctx, &feesv1.ListBillsRequest{PageToken: "stale"})
	assertError(t, err, connect.CodeInvalidArgument, handler.ReasonInvalidPageToken)

	_, err = ht.handler.ListBillLineItems(ctx, &feesv1.ListBillLineItemsRequest{BillId: billID})
	assertError(t, err, connect.CodeInternal, "")

	var connectErr *connect.Error
	if errors.As(err, &connectErr) && connectErr.Message() != "internal error" {
		t.Errorf("internal error message = %q, want it to reveal nothing", connectErr.Message())
	}
}

func newHandlerTest(t *testing.T) *handlerTest {
	t.Helper()

	ctrl := gomock.NewController(t)
	workflows := NewMockBillWorkflows(ctrl)
	store := NewMockBillStore(ctrl)

	return &handlerTest{
		handler: handler.NewBillHandler(workflows, store, func() handler.Settings { return settings },
			func() time.Time { return now }),
		workflows: workflows,
		store:     store,
	}
}

func createRequest(grace *durationpb.Duration) *feesv1.CreateBillRequest {
	return &feesv1.CreateBillRequest{
		CustomerId:       customerID,
		CurrencyCode:     usd,
		BillingMonth:     "2026-12",
		CloseGracePeriod: grace,
	}
}

// date is 00:00 UTC on the first day of the month.
func date(year int, month time.Month) time.Time {
	return time.Date(year, month, 1, 0, 0, 0, 0, time.UTC)
}

func addRequest() *feesv1.AddLineItemRequest {
	return &feesv1.AddLineItemRequest{
		BillId:         billID,
		IdempotencyKey: "fee-1",
		Description:    "Wire fee",
		Amount:         &moneypb.Money{CurrencyCode: usd, Units: 15},
	}
}

// openBill is the bill CreateBill asks for with createRequest(nil).
func openBill(t *testing.T) *feesv1.Bill {
	t.Helper()

	total, err := money.FromMinorUnits(0, usd)
	if err != nil {
		t.Fatalf("FromMinorUnits: %v", err)
	}

	return &feesv1.Bill{
		Id:               billID,
		CustomerId:       customerID,
		CurrencyCode:     usd,
		Status:           feesv1.BillStatus_BILL_STATUS_OPEN,
		PeriodStartAt:    timestamppb.New(periodStart),
		PeriodEndAt:      timestamppb.New(periodEnd),
		CloseGracePeriod: durationpb.New(24 * time.Hour),
		Total:            total,
		CreatedAt:        timestamppb.New(now),
	}
}

func closedBill(t *testing.T) *feesv1.Bill {
	t.Helper()

	bill := openBill(t)
	bill.Status = feesv1.BillStatus_BILL_STATUS_CLOSED

	return bill
}

func rejection(errorType string) error {
	return temporal.NewApplicationError("rejected: "+errorType, errorType)
}

func notRunning() error {
	return fmt.Errorf("%w: workflow not found", workflow.ErrNotRunning)
}

// protoEq matches a protobuf message equal to want.
func protoEq(want proto.Message) gomock.Matcher {
	return gomock.Cond(func(got any) bool {
		message, ok := got.(proto.Message)

		return ok && proto.Equal(message, want)
	})
}

func assertProtoEqual(t *testing.T, want, got proto.Message) {
	t.Helper()

	if !proto.Equal(want, got) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// assertError checks err's Connect code and, unless wantReason is empty, its ErrorInfo reason and domain.
func assertError(t *testing.T, err error, wantCode connect.Code, wantReason string) {
	t.Helper()

	if code := connect.CodeOf(err); code != wantCode {
		t.Fatalf("error = %v (code %s), want code %s", err, code, wantCode)
	}

	if wantReason == "" {
		return
	}

	info := errorInfoOf(err)
	if info == nil {
		t.Errorf("error %v has no ErrorInfo, want reason %s", err, wantReason)

		return
	}

	if info.GetReason() != wantReason || info.GetDomain() == "" {
		t.Errorf("ErrorInfo = %v, want reason %s with a domain", info, wantReason)
	}
}

// errorInfoOf returns the ErrorInfo detail of a Connect error, or nil.
func errorInfoOf(err error) *errdetails.ErrorInfo {
	var connectErr *connect.Error
	if !errors.As(err, &connectErr) {
		return nil
	}

	for _, detail := range connectErr.Details() {
		if message, err := connectproto.UnmarshalErrorDetail(detail); err == nil {
			if info, ok := message.(*errdetails.ErrorInfo); ok {
				return info
			}
		}
	}

	return nil
}
