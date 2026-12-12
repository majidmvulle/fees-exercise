package server_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"go.uber.org/mock/gomock"
	"google.golang.org/genproto/googleapis/type/money"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	feesv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/v1"
	"github.com/majidmvulle/fees-exercise/gen/go/fees/v1/feesv1connect"
	"github.com/majidmvulle/fees-exercise/internal/server"
)

const (
	billID     = "3f2c5a1e-7b4d-5c6e-8f90-a1b2c3d4e5f6"
	customerID = "cus_123"
)

func TestNewMux_CreateBillREST(t *testing.T) {
	t.Parallel()

	billService, srv := newTestServer(t)
	want := &feesv1.CreateBillRequest{
		CustomerId:    customerID,
		CurrencyCode:  "OMR",
		PeriodStartAt: timestamppb.New(mustTime(t, "2026-12-01T00:00:00Z")),
		PeriodEndAt:   timestamppb.New(mustTime(t, "2027-01-01T00:00:00Z")),
	}
	billService.EXPECT().CreateBill(gomock.Any(), protoEq(want)).Return(&feesv1.CreateBillResponse{}, nil)

	status, _ := doREST(t, srv, http.MethodPost, "/v1/customers/"+customerID+"/bills",
		`{"currencyCode":"OMR","periodStartAt":"2026-12-01T00:00:00Z","periodEndAt":"2027-01-01T00:00:00Z"}`)

	assertStatus(t, http.StatusOK, status)
}

func TestNewMux_GetBillREST(t *testing.T) {
	t.Parallel()

	billService, srv := newTestServer(t)
	billService.EXPECT().GetBill(gomock.Any(), protoEq(&feesv1.GetBillRequest{BillId: billID})).
		Return(&feesv1.GetBillResponse{Bill: &feesv1.Bill{Id: billID}}, nil)

	status, body := doREST(t, srv, http.MethodGet, "/v1/bills/"+billID, "")

	assertStatus(t, http.StatusOK, status)

	if !strings.Contains(body, billID) {
		t.Errorf("body %s does not contain the bill", body)
	}
}

func TestNewMux_GetCurrentBillREST(t *testing.T) {
	t.Parallel()

	billService, srv := newTestServer(t)
	want := &feesv1.GetCurrentBillRequest{CustomerId: customerID, CurrencyCode: "USD"}
	billService.EXPECT().GetCurrentBill(gomock.Any(), protoEq(want)).Return(&feesv1.GetCurrentBillResponse{}, nil)

	status, _ := doREST(t, srv, http.MethodGet, "/v1/customers/"+customerID+"/bills:current?currency_code=USD", "")

	assertStatus(t, http.StatusOK, status)
}

func TestNewMux_GetCurrentBillRequiresACurrency(t *testing.T) {
	t.Parallel()

	_, srv := newTestServer(t)

	status, _ := doREST(t, srv, http.MethodGet, "/v1/customers/"+customerID+"/bills:current", "")

	assertStatus(t, http.StatusBadRequest, status)
}

func TestNewMux_ListBillsREST(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		path string
		want *feesv1.ListBillsRequest
	}{
		{
			name: "all customers",
			path: "/v1/bills?status=BILL_STATUS_OPEN&pageSize=10",
			want: &feesv1.ListBillsRequest{Status: feesv1.BillStatus_BILL_STATUS_OPEN, PageSize: 10},
		},
		{
			name: "one customer",
			path: "/v1/customers/" + customerID + "/bills?currencyCode=GEL&pageToken=abc",
			want: &feesv1.ListBillsRequest{CustomerId: customerID, CurrencyCode: "GEL", PageToken: "abc"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			billService, srv := newTestServer(t)
			billService.EXPECT().ListBills(gomock.Any(), protoEq(tt.want)).Return(&feesv1.ListBillsResponse{}, nil)

			status, _ := doREST(t, srv, http.MethodGet, tt.path, "")

			assertStatus(t, http.StatusOK, status)
		})
	}
}

func TestNewMux_AddLineItemREST(t *testing.T) {
	t.Parallel()

	billService, srv := newTestServer(t)
	want := &feesv1.AddLineItemRequest{
		BillId:         billID,
		IdempotencyKey: "fee-1",
		Description:    "Wire transfer",
		Amount:         &money.Money{CurrencyCode: "USD", Units: 1, Nanos: 500_000_000},
	}
	billService.EXPECT().AddLineItem(gomock.Any(), protoEq(want)).Return(&feesv1.AddLineItemResponse{}, nil)

	status, _ := doREST(t, srv, http.MethodPost, "/v1/bills/"+billID+"/line-items",
		`{"idempotencyKey":"fee-1","description":"Wire transfer",`+
			`"amount":{"currencyCode":"USD","units":"1","nanos":500000000}}`)

	assertStatus(t, http.StatusOK, status)
}

func TestNewMux_ListBillLineItemsREST(t *testing.T) {
	t.Parallel()

	billService, srv := newTestServer(t)
	want := &feesv1.ListBillLineItemsRequest{BillId: billID, PageSize: 20}
	billService.EXPECT().ListBillLineItems(gomock.Any(), protoEq(want)).Return(&feesv1.ListBillLineItemsResponse{}, nil)

	status, _ := doREST(t, srv, http.MethodGet, "/v1/bills/"+billID+"/line-items?pageSize=20", "")

	assertStatus(t, http.StatusOK, status)
}

func TestNewMux_CloseBillREST(t *testing.T) {
	t.Parallel()

	billService, srv := newTestServer(t)
	billService.EXPECT().CloseBill(gomock.Any(), protoEq(&feesv1.CloseBillRequest{BillId: billID})).
		Return(&feesv1.CloseBillResponse{}, nil)

	status, _ := doREST(t, srv, http.MethodPost, "/v1/bills/"+billID+":close", "{}")

	assertStatus(t, http.StatusOK, status)
}

func TestNewMux_RejectsInvalidRequestsBeforeTheHandler(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{name: "bill ID not a UUID", method: http.MethodGet, path: "/v1/bills/not-a-uuid"},
		{
			name: "unsupported currency", method: http.MethodPost, path: "/v1/customers/" + customerID + "/bills",
			body: `{"currencyCode":"EUR","periodStartAt":"2026-12-01T00:00:00Z","periodEndAt":"2027-01-01T00:00:00Z"}`,
		},
		{
			name: "period ends before it starts", method: http.MethodPost, path: "/v1/customers/" + customerID + "/bills",
			body: `{"currencyCode":"USD","periodStartAt":"2026-12-01T00:00:00Z","periodEndAt":"2026-11-01T00:00:00Z"}`,
		},
		{
			name: "grace period over 7 days", method: http.MethodPost, path: "/v1/customers/" + customerID + "/bills",
			body: `{"currencyCode":"USD","periodStartAt":"2026-12-01T00:00:00Z",` +
				`"periodEndAt":"2027-01-01T00:00:00Z","closeGracePeriod":"604801s"}`,
		},
		{
			name: "zero amount", method: http.MethodPost, path: "/v1/bills/" + billID + "/line-items",
			body: `{"idempotencyKey":"k","description":"d","amount":{"currencyCode":"USD","units":"0"}}`,
		},
		{
			name: "missing idempotency key", method: http.MethodPost, path: "/v1/bills/" + billID + "/line-items",
			body: `{"description":"d","amount":{"currencyCode":"USD","units":"1"}}`,
		},
		{name: "page size over 200", method: http.MethodGet, path: "/v1/bills?pageSize=201"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// The mock has no expectations, so any call reaching the handler fails the test.
			_, srv := newTestServer(t)

			status, _ := doREST(t, srv, tt.method, tt.path, tt.body)

			assertStatus(t, http.StatusBadRequest, status)
		})
	}
}

func TestNewMux_MapsErrorCodesToHTTPStatuses(t *testing.T) {
	t.Parallel()

	tests := []struct {
		code connect.Code
		want int
	}{
		{code: connect.CodeNotFound, want: http.StatusNotFound},
		{code: connect.CodeAlreadyExists, want: http.StatusConflict},
		{code: connect.CodeFailedPrecondition, want: http.StatusBadRequest},
		{code: connect.CodeUnavailable, want: http.StatusServiceUnavailable},
	}

	for _, tt := range tests {
		t.Run(tt.code.String(), func(t *testing.T) {
			t.Parallel()

			billService, srv := newTestServer(t)
			billService.EXPECT().GetBill(gomock.Any(), gomock.Any()).
				Return(nil, connect.NewError(tt.code, "from handler"))

			status, _ := doREST(t, srv, http.MethodGet, "/v1/bills/"+billID, "")

			assertStatus(t, tt.want, status)
		})
	}
}

func TestNewMux_ServesTheConnectProtocol(t *testing.T) {
	t.Parallel()

	billService, srv := newTestServer(t)
	billService.EXPECT().GetBill(gomock.Any(), protoEq(&feesv1.GetBillRequest{BillId: billID})).
		Return(&feesv1.GetBillResponse{Bill: &feesv1.Bill{Id: billID}}, nil)

	client := feesv1connect.NewBillServiceClient(connect.NewClient(connecthttp.NewTransport(srv.Client(), srv.URL)))

	res, err := client.GetBill(t.Context(), &feesv1.GetBillRequest{BillId: billID})
	if err != nil {
		t.Fatalf("GetBill: %v", err)
	}

	if got := res.GetBill().GetId(); got != billID {
		t.Errorf("bill ID = %q, want %q", got, billID)
	}

	_, err = client.GetBill(t.Context(), &feesv1.GetBillRequest{BillId: "not-a-uuid"})
	if got := connect.CodeOf(err); got != connect.CodeInvalidArgument {
		t.Errorf("code for an invalid bill ID = %v, want %v", got, connect.CodeInvalidArgument)
	}
}

func newTestServer(t *testing.T) (*MockBillServiceHandler, *httptest.Server) {
	t.Helper()

	billService := NewMockBillServiceHandler(gomock.NewController(t))

	mux, err := server.NewMux(billService)
	if err != nil {
		t.Fatalf("NewMux: %v", err)
	}

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return billService, srv
}

func doREST(t *testing.T, srv *httptest.Server, method, path, body string) (int, string) {
	t.Helper()

	req, err := http.NewRequestWithContext(context.Background(), method, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatalf("building request: %v", err)
	}

	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}

	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}

	resBody, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("reading response: %v", err)
	}

	if err := res.Body.Close(); err != nil {
		t.Fatalf("closing response: %v", err)
	}

	return res.StatusCode, string(resBody)
}

func assertStatus(t *testing.T, want, got int) {
	t.Helper()

	if got != want {
		t.Errorf("HTTP status = %d, want %d", got, want)
	}
}

func protoEq(want proto.Message) gomock.Matcher {
	return gomock.Cond(func(got proto.Message) bool { return proto.Equal(got, want) })
}

func mustTime(t *testing.T, value string) time.Time {
	t.Helper()

	instant, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatalf("time %q: %v", value, err)
	}

	return instant
}
