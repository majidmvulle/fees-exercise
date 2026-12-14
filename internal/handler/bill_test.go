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

	storagev1 "github.com/majidmvulle/fees-exercise/gen/go/fees/storage/v1"
	feesv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/v1"
	workflowv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/workflow/v1"
	"github.com/majidmvulle/fees-exercise/internal/handler"
	"github.com/majidmvulle/fees-exercise/internal/money"
	"github.com/majidmvulle/fees-exercise/internal/pagetoken"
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
		WorkflowTimeout:         5 * time.Second,
	}
)

// handlerTest is a BillHandler with mocked workflows and store.
type handlerTest struct {
	handler   *handler.BillHandler
	workflows *MockBillWorkflows
	store     *MockBillStore
}

// currentBillCase is a GetCurrentBill scenario: the time, what the workflows answer, and the bill expected, nil for
// NOT_FOUND.
type currentBillCase struct {
	name   string
	now    time.Time
	expect func(ht *handlerTest)
	want   *feesv1.Bill
}

// closeBillCase is a CloseBill request at a time, the calls it should make and the error it should get.
type closeBillCase struct {
	name       string
	at         time.Time
	early      bool
	expect     func(ht *handlerTest)
	wantCode   connect.Code
	wantReason string
}

func TestCreateBill_StartsTheWorkflowWithTheDefaultsApplied(t *testing.T) {
	t.Parallel()

	ht := newHandlerTest(t)
	created := openBill(t)

	ht.store.EXPECT().GetBill(gomock.Any(), billID).Return(nil, repository.ErrNotFound)
	ht.workflows.EXPECT().Initialise(gomock.Any(), protoEq(&workflowv1.BillWorkflowInput{
		Bill:   created,
		Limits: &workflowv1.Limits{MaxLineItems: 100, MaxLineItemsBytes: workflow.DefaultMaxLineItemsBytes},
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

	// An open bill is held only by its workflow, which tells the first Initialise apart from a repeat.
	ht.store.EXPECT().GetBill(gomock.Any(), billID).Return(nil, repository.ErrNotFound).Times(2)
	gomock.InOrder(
		ht.workflows.EXPECT().Initialise(gomock.Any(), gomock.Any()).
			Return(&workflowv1.InitialiseResult{Bill: created, Created: true}, nil),
		ht.workflows.EXPECT().Initialise(gomock.Any(), gomock.Any()).
			Return(&workflowv1.InitialiseResult{Bill: created, Created: false}, nil),
	)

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
		ht.store.EXPECT().GetBill(gomock.Any(), november).Return(nil, repository.ErrNotFound).AnyTimes()
		ht.workflows.EXPECT().Bill(gomock.Any(), november).Return(nil, notRunning())

		_, err := ht.handler.CreateBill(t.Context(), proto.CloneOf(request))
		assertError(t, err, connect.CodeInvalidArgument, handler.ReasonInvalidPeriod)
	})

	t.Run("repeat for a bill its workflow is still charging", func(t *testing.T) {
		t.Parallel()

		charging := closedBill(t)
		charging.Id = november

		ht := newHandlerTest(t)
		ht.store.EXPECT().GetBill(gomock.Any(), november).Return(nil, repository.ErrNotFound).Times(2)
		ht.workflows.EXPECT().Bill(gomock.Any(), november).Return(charging, nil)

		response, err := ht.handler.CreateBill(t.Context(), proto.CloneOf(request))
		if err != nil {
			t.Fatalf("CreateBill: %v", err)
		}

		assertProtoEqual(t, charging, response.GetBill())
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

func TestCreateBill_AWorkflowStartedWithAnotherCurrencyIsAlreadyExists(t *testing.T) {
	t.Parallel()

	// Two creates for the same month raced: the other one's start won, with GEL, but this one's Initialise reached
	// the workflow first, so it is the one told created.
	ht := newHandlerTest(t)
	inGEL := openBill(t)
	inGEL.CurrencyCode = "GEL"

	ht.store.EXPECT().GetBill(gomock.Any(), billID).Return(nil, repository.ErrNotFound)
	ht.workflows.EXPECT().Initialise(gomock.Any(), gomock.Any()).
		Return(&workflowv1.InitialiseResult{Bill: inGEL, Created: true}, nil)

	_, err := ht.handler.CreateBill(t.Context(), createRequest(nil))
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
		{rejection(workflow.ErrorTypeBillClosed), connect.CodeFailedPrecondition, handler.ReasonBillClosed},
		{rejection(workflow.ErrorTypePeriodNotStarted), connect.CodeFailedPrecondition, handler.ReasonPeriodNotStarted},
		{rejection(workflow.ErrorTypeInvalidLineItem), connect.CodeInvalidArgument, handler.ReasonInvalidLineItem},
		{
			rejection(workflow.ErrorTypeIdempotencyKeyReused), connect.CodeAlreadyExists,
			handler.ReasonIdempotencyKeyReused,
		},
		{rejection(workflow.ErrorTypeTooManyLineItems), connect.CodeFailedPrecondition, handler.ReasonTooManyLineItems},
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

func TestAddLineItem_ARetryAfterTheBillFinishedGetsTheStoredLineItem(t *testing.T) {
	t.Parallel()

	// The first attempt's answer was lost, and the bill closed, charged and was stored before the client retried.
	ht := newHandlerTest(t)
	request := addRequest()
	bill := closedBill(t)
	item := storedLineItem(request)

	ht.workflows.EXPECT().AddLineItem(gomock.Any(), gomock.Any()).Return(nil, notRunning())
	ht.store.EXPECT().GetBill(gomock.Any(), billID).Return(bill, nil)
	ht.store.EXPECT().GetLineItem(gomock.Any(), billID, request.GetIdempotencyKey()).Return(item, nil)

	response, err := ht.handler.AddLineItem(t.Context(), request)
	if err != nil {
		t.Fatalf("AddLineItem: %v", err)
	}

	assertProtoEqual(t, &feesv1.AddLineItemResponse{LineItem: item, Bill: bill}, response)
}

func TestAddLineItem_ExplainsAWorkflowThatIsNotRunning(t *testing.T) {
	t.Parallel()

	request := addRequest()
	otherDescription := storedLineItem(request)
	otherDescription.Description = "Another fee"
	otherAmount := storedLineItem(request)
	otherAmount.OriginalAmount = &moneypb.Money{CurrencyCode: usd, Units: 16}

	tests := []struct {
		name       string
		billErr    error
		stored     *feesv1.LineItem
		itemErr    error
		wantCode   connect.Code
		wantReason string
	}{
		{name: "no such bill", billErr: repository.ErrNotFound, wantCode: connect.CodeNotFound,
			wantReason: handler.ReasonBillNotFound},
		{name: "closed bill, new key", itemErr: repository.ErrNotFound, wantCode: connect.CodeFailedPrecondition,
			wantReason: handler.ReasonBillClosed},
		{name: "key used for another description", stored: otherDescription, wantCode: connect.CodeAlreadyExists,
			wantReason: handler.ReasonIdempotencyKeyReused},
		{name: "key used for another amount", stored: otherAmount, wantCode: connect.CodeAlreadyExists,
			wantReason: handler.ReasonIdempotencyKeyReused},
		{name: "store fails", itemErr: errors.New("connection reset"), wantCode: connect.CodeInternal},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ht := newHandlerTest(t)
			ht.workflows.EXPECT().AddLineItem(gomock.Any(), gomock.Any()).Return(nil, notRunning())

			if tt.billErr != nil {
				ht.store.EXPECT().GetBill(gomock.Any(), billID).Return(nil, tt.billErr)
			} else {
				ht.store.EXPECT().GetBill(gomock.Any(), billID).Return(closedBill(t), nil)
				ht.store.EXPECT().GetLineItem(gomock.Any(), billID, request.GetIdempotencyKey()).
					Return(tt.stored, tt.itemErr)
			}

			_, err := ht.handler.AddLineItem(t.Context(), request)
			assertError(t, err, tt.wantCode, tt.wantReason)
		})
	}
}

func TestCloseBill(t *testing.T) {
	t.Parallel()

	tests := closeBillCases(t)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ht := newHandlerTestAt(t, tt.at)
			tt.expect(ht)

			_, err := ht.handler.CloseBill(t.Context(), &feesv1.CloseBillRequest{BillId: billID, CloseEarly: tt.early})
			if tt.wantReason == "" {
				if err != nil {
					t.Errorf("CloseBill: %v", err)
				}

				return
			}

			assertError(t, err, tt.wantCode, tt.wantReason)
		})
	}
}

// closeBillCases returns TestCloseBill's cases.
func closeBillCases(t *testing.T) []closeBillCase {
	t.Helper()

	return []closeBillCase{
		{
			name: "as the month ends", at: periodEnd,
			expect: func(ht *handlerTest) {
				ht.workflows.EXPECT().Describe(gomock.Any(), billID).Return(openBill(t), nil)
				ht.workflows.EXPECT().Close(gomock.Any(), billID).Return(nil)
			},
		},
		{
			// A scheduler that closes the current month by mistake must not end its billing.
			name: "before the month ends", at: periodEnd.Add(-time.Second),
			expect: func(ht *handlerTest) {
				ht.workflows.EXPECT().Describe(gomock.Any(), billID).Return(openBill(t), nil)
			},
			wantCode: connect.CodeFailedPrecondition, wantReason: handler.ReasonPeriodNotEnded,
		},
		{
			name: "before the month ends, asked to close early", at: now, early: true,
			expect: func(ht *handlerTest) {
				ht.workflows.EXPECT().Describe(gomock.Any(), billID).Return(openBill(t), nil)
				ht.workflows.EXPECT().Close(gomock.Any(), billID).Return(nil)
			},
		},
		{
			name: "already closed and stored", at: now,
			expect: func(ht *handlerTest) {
				ht.workflows.EXPECT().Describe(gomock.Any(), billID).Return(nil, notRunning())
				ht.store.EXPECT().GetBill(gomock.Any(), billID).Return(closedBill(t), nil)
			},
		},
		{
			name: "missing", at: now,
			expect: func(ht *handlerTest) {
				ht.workflows.EXPECT().Describe(gomock.Any(), billID).Return(nil, notRunning())
				ht.store.EXPECT().GetBill(gomock.Any(), billID).Return(nil, repository.ErrNotFound)
			},
			wantCode: connect.CodeNotFound, wantReason: handler.ReasonBillNotFound,
		},
		{
			name: "finished between the check and the signal", at: periodEnd,
			expect: func(ht *handlerTest) {
				ht.workflows.EXPECT().Describe(gomock.Any(), billID).Return(openBill(t), nil)
				ht.workflows.EXPECT().Close(gomock.Any(), billID).Return(notRunning())
				ht.store.EXPECT().GetBill(gomock.Any(), billID).Return(closedBill(t), nil)
			},
		},
		{
			name: "Temporal unavailable", at: periodEnd,
			expect: func(ht *handlerTest) {
				ht.workflows.EXPECT().Describe(gomock.Any(), billID).Return(nil, workflow.ErrUnavailable)
			},
			wantCode: connect.CodeUnavailable, wantReason: handler.ReasonWorkflowUnavailable,
		},
	}
}

func TestGetBill_ReadsWhereTheBillIs(t *testing.T) {
	t.Parallel()

	stored, running := closedBill(t), openBill(t)

	tests := []struct {
		name   string
		expect func(ht *handlerTest)
		want   *feesv1.Bill
	}{
		{
			name:   "finished bill, from Postgres",
			expect: func(ht *handlerTest) { ht.store.EXPECT().GetBill(gomock.Any(), billID).Return(stored, nil) },
			want:   stored,
		},
		{
			name: "open bill, from its workflow",
			expect: func(ht *handlerTest) {
				ht.store.EXPECT().GetBill(gomock.Any(), billID).Return(nil, repository.ErrNotFound)
				ht.workflows.EXPECT().Bill(gomock.Any(), billID).Return(running, nil)
			},
			want: running,
		},
		{
			name: "bill stored while it was looked for",
			expect: func(ht *handlerTest) {
				gomock.InOrder(
					ht.store.EXPECT().GetBill(gomock.Any(), billID).Return(nil, repository.ErrNotFound),
					ht.workflows.EXPECT().Bill(gomock.Any(), billID).Return(nil, notRunning()),
					ht.store.EXPECT().GetBill(gomock.Any(), billID).Return(stored, nil),
				)
			},
			want: stored,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ht := newHandlerTest(t)
			tt.expect(ht)

			got, err := ht.handler.GetBill(t.Context(), &feesv1.GetBillRequest{BillId: billID})
			if err != nil {
				t.Fatalf("GetBill: %v", err)
			}

			assertProtoEqual(t, tt.want, got.GetBill())
		})
	}
}

func TestGetBill_MapsErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		workflowErr error
		wantCode    connect.Code
		wantReason  string
	}{
		{"in neither place", notRunning(), connect.CodeNotFound, handler.ReasonBillNotFound},
		{
			"workflow does not answer", fmt.Errorf("%w: no worker", workflow.ErrUnavailable), connect.CodeUnavailable,
			handler.ReasonWorkflowUnavailable,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ht := newHandlerTest(t)
			ht.store.EXPECT().GetBill(gomock.Any(), billID).Return(nil, repository.ErrNotFound).AnyTimes()
			ht.workflows.EXPECT().Bill(gomock.Any(), billID).Return(nil, tt.workflowErr)

			_, err := ht.handler.GetBill(t.Context(), &feesv1.GetBillRequest{BillId: billID})
			assertError(t, err, tt.wantCode, tt.wantReason)
		})
	}

	t.Run("Postgres fails", func(t *testing.T) {
		t.Parallel()

		ht := newHandlerTest(t)
		ht.store.EXPECT().GetBill(gomock.Any(), billID).Return(nil, errors.New("connection reset"))

		_, err := ht.handler.GetBill(t.Context(), &feesv1.GetBillRequest{BillId: billID})
		assertError(t, err, connect.CodeInternal, "")

		var connectErr *connect.Error
		if errors.As(err, &connectErr) && connectErr.Message() != "internal error" {
			t.Errorf("internal error message = %q, want it to reveal nothing", connectErr.Message())
		}
	})
}

func TestGetCurrentBill_AsksTheWorkflowsOfMonthsThatCanAcceptFees(t *testing.T) {
	t.Parallel()

	for _, tt := range currentBillCases(t) {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ht := newHandlerTestAt(t, tt.now)
			tt.expect(ht)

			got, err := ht.handler.GetCurrentBill(t.Context(), &feesv1.GetCurrentBillRequest{CustomerId: customerID})
			if tt.want == nil {
				assertError(t, err, connect.CodeNotFound, handler.ReasonBillNotFound)

				return
			}

			if err != nil {
				t.Fatalf("GetCurrentBill: %v", err)
			}

			assertProtoEqual(t, tt.want, got.GetBill())
		})
	}
}

func currentBillCases(t *testing.T) []currentBillCase {
	t.Helper()

	november := openBill(t)
	november.Id = workflow.BillID(customerID, date(2026, 11))
	november.PeriodStartAt = timestamppb.New(date(2026, 11))
	november.PeriodEndAt = timestamppb.New(date(2026, 12))

	return []currentBillCase{
		{
			name: "this month's bill",
			now:  now,
			expect: func(ht *handlerTest) {
				ht.workflows.EXPECT().Bill(gomock.Any(), billID).Return(openBill(t), nil)
			},
			want: openBill(t),
		},
		{
			name: "last month's bill in its grace period",
			now:  date(2026, 12).Add(12 * time.Hour),
			expect: func(ht *handlerTest) {
				gomock.InOrder(
					ht.workflows.EXPECT().Bill(gomock.Any(), billID).Return(nil, notRunning()),
					ht.workflows.EXPECT().Bill(gomock.Any(), november.GetId()).Return(november, nil),
				)
			},
			want: november,
		},
		{
			// now is 2026-12-13: November's longest possible grace period ended on 2026-12-08, so it isn't asked.
			name: "no bill",
			now:  now,
			expect: func(ht *handlerTest) {
				ht.workflows.EXPECT().Bill(gomock.Any(), billID).Return(nil, notRunning())
			},
		},
		{
			name: "this month's bill is closing",
			now:  now,
			expect: func(ht *handlerTest) {
				ht.workflows.EXPECT().Bill(gomock.Any(), billID).Return(closedBill(t), nil)
			},
		},
	}
}

// listRequest is a ListBills request for one customer, two bills a page.
func listRequest() *feesv1.ListBillsRequest {
	return &feesv1.ListBillsRequest{CustomerId: customerID, PageSize: 2}
}

func TestListBills_FillsAShortPageOfRunningBillsWithStoredOnes(t *testing.T) {
	t.Parallel()

	ht := newHandlerTest(t)
	ht.workflows.EXPECT().ListRunningBills(gomock.Any(), protoEq(listRequest()), nil, int32(2)).
		Return([]*feesv1.Bill{openBill(t)}, nil, nil)
	ht.store.EXPECT().ListBills(gomock.Any(), protoEq(&feesv1.ListBillsRequest{CustomerId: customerID, PageSize: 1})).
		Return(&feesv1.ListBillsResponse{Bills: []*feesv1.Bill{closedBill(t)}, NextPageToken: "stored-2"}, nil)

	got, err := ht.handler.ListBills(t.Context(), listRequest())
	if err != nil {
		t.Fatalf("ListBills: %v", err)
	}

	if len(got.GetBills()) != 2 || got.GetNextPageToken() != "stored-2" {
		t.Errorf("ListBills = %v, want the running bill, the stored one and the store's next token", got)
	}
}

func TestListBills_ContinuesThroughTheRunningBills(t *testing.T) {
	t.Parallel()

	ht := newHandlerTest(t)
	gomock.InOrder(
		ht.workflows.EXPECT().ListRunningBills(gomock.Any(), gomock.Any(), nil, int32(2)).
			Return([]*feesv1.Bill{openBill(t), openBill(t)}, []byte("visibility-2"), nil),
		ht.workflows.EXPECT().ListRunningBills(gomock.Any(), gomock.Any(), []byte("visibility-2"), int32(2)).
			Return(nil, nil, nil),
	)
	ht.store.EXPECT().ListBills(gomock.Any(), gomock.Any()).Return(&feesv1.ListBillsResponse{}, nil)

	got, err := ht.handler.ListBills(t.Context(), listRequest())
	if err != nil {
		t.Fatalf("ListBills: %v", err)
	}

	continued := listRequest()
	continued.PageToken = got.GetNextPageToken()

	if _, err := ht.handler.ListBills(t.Context(), continued); err != nil {
		t.Errorf("ListBills with the running token: %v", err)
	}
}

func TestListBills_MovesFromAFullLastPageOfRunningBillsToTheStoredOnes(t *testing.T) {
	t.Parallel()

	ht := newHandlerTest(t)
	ht.workflows.EXPECT().ListRunningBills(gomock.Any(), gomock.Any(), nil, int32(2)).
		Return([]*feesv1.Bill{openBill(t), openBill(t)}, nil, nil)

	got, err := ht.handler.ListBills(t.Context(), listRequest())
	if err != nil {
		t.Fatalf("ListBills: %v", err)
	}

	storedStart := pagetoken.Encode(&storagev1.PageToken{FilterDigest: pagetoken.ForBills(listRequest()), Stored: true})
	if got.GetNextPageToken() != storedStart {
		t.Fatalf("next_page_token = %q, want the start of the stored bills", got.GetNextPageToken())
	}

	continued := listRequest()
	continued.PageToken = storedStart

	ht.store.EXPECT().ListBills(gomock.Any(), protoEq(continued)).
		Return(&feesv1.ListBillsResponse{Bills: []*feesv1.Bill{closedBill(t)}}, nil)

	if page, err := ht.handler.ListBills(t.Context(), continued); err != nil || len(page.GetBills()) != 1 {
		t.Errorf("ListBills of the stored bills = %v, %v", page, err)
	}
}

func TestListBills_OpenBillsAreOnlyRunning(t *testing.T) {
	t.Parallel()

	ht := newHandlerTest(t)
	ht.workflows.EXPECT().ListRunningBills(gomock.Any(), gomock.Any(), nil, int32(50)).
		Return([]*feesv1.Bill{openBill(t)}, nil, nil)

	open := &feesv1.ListBillsRequest{Status: feesv1.BillStatus_BILL_STATUS_OPEN}
	if got, err := ht.handler.ListBills(t.Context(), open); err != nil || got.GetNextPageToken() != "" {
		t.Errorf("ListBills of open bills = %v, %v; want one page and no store call", got, err)
	}
}

func TestListBills_RejectsABadPageToken(t *testing.T) {
	t.Parallel()

	_, err := newHandlerTest(t).handler.ListBills(t.Context(), &feesv1.ListBillsRequest{PageToken: "stale"})
	assertError(t, err, connect.CodeInvalidArgument, handler.ReasonInvalidPageToken)
}

func TestListBillLineItems_ReadsWhereTheBillIs(t *testing.T) {
	t.Parallel()

	request := &feesv1.ListBillLineItemsRequest{BillId: billID}
	page := &feesv1.ListBillLineItemsResponse{LineItems: []*feesv1.LineItem{{IdempotencyKey: "fee-1"}}}

	tests := []struct {
		name   string
		expect func(ht *handlerTest)
	}{
		{
			name: "finished bill, from Postgres",
			expect: func(ht *handlerTest) {
				ht.store.EXPECT().ListBillLineItems(gomock.Any(), protoEq(request)).Return(page, nil)
			},
		},
		{
			name: "open bill, from its workflow",
			expect: func(ht *handlerTest) {
				ht.store.EXPECT().ListBillLineItems(gomock.Any(), gomock.Any()).Return(nil, repository.ErrNotFound)
				ht.workflows.EXPECT().ListLineItems(gomock.Any(), protoEq(request), int32(50)).Return(page, nil)
			},
		},
		{
			name: "bill stored while it was looked for",
			expect: func(ht *handlerTest) {
				gomock.InOrder(
					ht.store.EXPECT().ListBillLineItems(gomock.Any(), gomock.Any()).Return(nil, repository.ErrNotFound),
					ht.workflows.EXPECT().ListLineItems(gomock.Any(), gomock.Any(), gomock.Any()).
						Return(nil, notRunning()),
					ht.store.EXPECT().ListBillLineItems(gomock.Any(), gomock.Any()).Return(page, nil),
				)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ht := newHandlerTest(t)
			tt.expect(ht)

			got, err := ht.handler.ListBillLineItems(t.Context(), request)
			if err != nil {
				t.Fatalf("ListBillLineItems: %v", err)
			}

			assertProtoEqual(t, page, got)
		})
	}
}

func newHandlerTest(t *testing.T) *handlerTest {
	t.Helper()

	return newHandlerTestAt(t, now)
}

// newHandlerTestAt returns a handlerTest whose clock reads at.
func newHandlerTestAt(t *testing.T, at time.Time) *handlerTest {
	t.Helper()

	ctrl := gomock.NewController(t)
	workflows := NewMockBillWorkflows(ctrl)
	store := NewMockBillStore(ctrl)

	return &handlerTest{
		handler: handler.NewBillHandler(workflows, store, func() handler.Settings { return settings },
			func() time.Time { return at }),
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

// storedLineItem is the line item Postgres holds for request, added when the bill was open.
func storedLineItem(request *feesv1.AddLineItemRequest) *feesv1.LineItem {
	return &feesv1.LineItem{
		Id:             "0194f2a0-0000-7000-8000-000000000001",
		BillId:         request.GetBillId(),
		IdempotencyKey: request.GetIdempotencyKey(),
		Description:    request.GetDescription(),
		Amount:         proto.CloneOf(request.GetAmount()),
		OriginalAmount: proto.CloneOf(request.GetAmount()),
		ExchangeRate:   "1",
		CreatedAt:      timestamppb.New(now),
	}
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
