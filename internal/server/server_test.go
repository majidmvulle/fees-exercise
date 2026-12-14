package server_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/connect/v2/connectproto"
	"go.uber.org/mock/gomock"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/genproto/googleapis/type/money"
	"google.golang.org/protobuf/proto"

	feesv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/v1"
	"github.com/majidmvulle/fees-exercise/gen/go/fees/v1/feesv1connect"
	"github.com/majidmvulle/fees-exercise/internal/handler"
	"github.com/majidmvulle/fees-exercise/internal/server"
)

const (
	billID       = "3f2c5a1e-7b4d-5c6e-8f90-a1b2c3d4e5f6"
	customerID   = "cus_123"
	feeKey       = "fee-1"
	feeText      = "Wire transfer"
	usd          = "USD"
	idempotentKV = "Idempotency-Key"
)

// restResponse is what a REST call returned.
type restResponse struct {
	status int
	header http.Header
	body   string
}

// invalidRequest is a request validation must reject before it reaches the handler.
type invalidRequest struct {
	name   string
	method string
	path   string
	body   string
}

func TestNewMux_CreateBillREST(t *testing.T) {
	t.Parallel()

	billService, srv := newTestServer(t)
	want := &feesv1.CreateBillRequest{
		CustomerId:   customerID,
		CurrencyCode: "OMR",
		BillingMonth: "2026-12",
	}
	billService.EXPECT().CreateBill(gomock.Any(), protoEq(want)).Return(&feesv1.CreateBillResponse{}, nil)

	status, _ := doREST(t, srv, http.MethodPost, "/v1/customers/"+customerID+"/bills",
		`{"currencyCode":"OMR","billingMonth":"2026-12"}`)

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
	want := &feesv1.GetCurrentBillRequest{CustomerId: customerID}
	billService.EXPECT().GetCurrentBill(gomock.Any(), protoEq(want)).Return(&feesv1.GetCurrentBillResponse{}, nil)

	status, _ := doREST(t, srv, http.MethodGet, "/v1/customers/"+customerID+"/bills:current", "")

	assertStatus(t, http.StatusOK, status)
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
		IdempotencyKey: feeKey,
		Description:    feeText,
		Amount:         &money.Money{CurrencyCode: usd, Units: 1, Nanos: 500_000_000},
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

	response := sendREST(t, srv, http.MethodPost, "/v1/bills/"+billID+":close", "{}", nil)

	// The close finishes asynchronously; the response says the request was delivered and where to read the bill.
	assertStatus(t, http.StatusAccepted, response.status)

	if got, want := response.header.Get("Location"), "/v1/bills/"+billID; got != want {
		t.Errorf("Location = %q, want %q", got, want)
	}
}

func TestNewMux_CreateBillThatCreatesIsCreated(t *testing.T) {
	t.Parallel()

	billService, srv := newTestServer(t)
	billService.EXPECT().CreateBill(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ *feesv1.CreateBillRequest) (*feesv1.CreateBillResponse, error) {
			info, _ := connect.CallInfoForServerContext(ctx)
			info.ResponseHeader().Set("Location", "/v1/bills/"+billID)

			return &feesv1.CreateBillResponse{Bill: &feesv1.Bill{Id: billID}}, nil
		})

	response := sendREST(t, srv, http.MethodPost, "/v1/customers/"+customerID+"/bills",
		`{"currencyCode":"OMR","billingMonth":"2026-12"}`, nil)

	assertStatus(t, http.StatusCreated, response.status)

	if got, want := response.header.Get("Location"), "/v1/bills/"+billID; got != want {
		t.Errorf("Location = %q, want %q", got, want)
	}
}

func TestNewMux_AddLineItemTakesTheIdempotencyKeyHeader(t *testing.T) {
	t.Parallel()

	const body = `{"description":"Wire transfer","amount":{"currencyCode":"USD","units":"1"}}`

	tests := []struct {
		name       string
		header     string
		body       string
		wantKey    string
		wantStatus int
	}{
		{name: "header only", header: feeKey, body: body, wantKey: feeKey, wantStatus: http.StatusOK},
		{
			name: "header and the same body key", header: feeKey, wantKey: feeKey, wantStatus: http.StatusOK,
			body: `{"idempotencyKey":"fee-1","description":"Wire transfer","amount":{"currencyCode":"USD","units":"1"}}`,
		},
		{
			name: "header and another body key", header: feeKey, wantStatus: http.StatusBadRequest,
			body: `{"idempotencyKey":"fee-2","description":"Wire transfer","amount":{"currencyCode":"USD","units":"1"}}`,
		},
		{name: "neither", body: body, wantStatus: http.StatusBadRequest},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			billService, srv := newTestServer(t)

			if tt.wantKey != "" {
				want := &feesv1.AddLineItemRequest{
					BillId: billID, IdempotencyKey: tt.wantKey, Description: feeText,
					Amount: &money.Money{CurrencyCode: usd, Units: 1},
				}
				billService.EXPECT().AddLineItem(gomock.Any(), protoEq(want)).Return(&feesv1.AddLineItemResponse{}, nil)
			}

			header := http.Header{}
			if tt.header != "" {
				header.Set(idempotentKV, tt.header)
			}

			response := sendREST(t, srv, http.MethodPost, "/v1/bills/"+billID+"/line-items", tt.body, header)

			assertStatus(t, tt.wantStatus, response.status)
		})
	}
}

func TestNewMux_IdempotencyKeyMismatchCarriesAReason(t *testing.T) {
	t.Parallel()

	// The mock has no expectations, so the request must not reach the handler.
	_, srv := newTestServer(t)

	client := feesv1connect.NewBillServiceClient(connect.NewClient(connecthttp.NewTransport(srv.Client(), srv.URL)))
	ctx, info := connect.NewClientContext(t.Context())
	info.RequestHeader().Set(idempotentKV, feeKey)

	_, err := client.AddLineItem(ctx, &feesv1.AddLineItemRequest{
		BillId: billID, IdempotencyKey: "fee-2", Description: feeText, Amount: &money.Money{CurrencyCode: usd, Units: 1},
	})

	if code := connect.CodeOf(err); code != connect.CodeInvalidArgument {
		t.Fatalf("AddLineItem code = %v, want %v", code, connect.CodeInvalidArgument)
	}

	if reason := errorReason(err); reason != handler.ReasonIdempotencyKeyMismatch {
		t.Errorf("reason = %q, want %q", reason, handler.ReasonIdempotencyKeyMismatch)
	}
}

func TestNewMux_IdempotencyKeyHeaderWorksOverConnect(t *testing.T) {
	t.Parallel()

	billService, srv := newTestServer(t)
	billService.EXPECT().AddLineItem(gomock.Any(), gomock.Cond(func(request *feesv1.AddLineItemRequest) bool {
		return request.GetIdempotencyKey() == feeKey
	})).Return(&feesv1.AddLineItemResponse{}, nil)

	client := feesv1connect.NewBillServiceClient(connect.NewClient(connecthttp.NewTransport(srv.Client(), srv.URL)))
	ctx, info := connect.NewClientContext(t.Context())
	info.RequestHeader().Set(idempotentKV, feeKey)

	_, err := client.AddLineItem(ctx, &feesv1.AddLineItemRequest{
		BillId: billID, Description: feeText, Amount: &money.Money{CurrencyCode: usd, Units: 1},
	})
	if err != nil {
		t.Errorf("AddLineItem with the key in a header: %v", err)
	}
}

func TestNewMux_RejectsInvalidRequestsBeforeTheHandler(t *testing.T) {
	t.Parallel()

	tests := invalidRequests()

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

// invalidRequests returns one request for each kind of invalid input.
func invalidRequests() []invalidRequest {
	return []invalidRequest{
		{name: "bill ID not a UUID", method: http.MethodGet, path: "/v1/bills/not-a-uuid"},
		{
			name: "unsupported currency", method: http.MethodPost, path: "/v1/customers/" + customerID + "/bills",
			body: `{"currencyCode":"EUR","billingMonth":"2026-12"}`,
		},
		{
			name: "billing month missing", method: http.MethodPost, path: "/v1/customers/" + customerID + "/bills",
			body: `{"currencyCode":"USD"}`,
		},
		{
			name: "billing month 13", method: http.MethodPost, path: "/v1/customers/" + customerID + "/bills",
			body: `{"currencyCode":"USD","billingMonth":"2026-13"}`,
		},
		{
			name: "billing month as a date", method: http.MethodPost, path: "/v1/customers/" + customerID + "/bills",
			body: `{"currencyCode":"USD","billingMonth":"2026-12-01"}`,
		},
		{
			name: "grace period over 7 days", method: http.MethodPost, path: "/v1/customers/" + customerID + "/bills",
			body: `{"currencyCode":"USD","billingMonth":"2026-12","closeGracePeriod":"604801s"}`,
		},
		{
			name: "zero amount", method: http.MethodPost, path: "/v1/bills/" + billID + "/line-items",
			body: `{"idempotencyKey":"k","description":"d","amount":{"currencyCode":"USD","units":"0"}}`,
		},
		{
			name: "unsupported fee currency", method: http.MethodPost, path: "/v1/bills/" + billID + "/line-items",
			body: `{"idempotencyKey":"k","description":"d","amount":{"currencyCode":"EUR","units":"1"}}`,
		},
		{
			name: "missing idempotency key", method: http.MethodPost, path: "/v1/bills/" + billID + "/line-items",
			body: `{"description":"d","amount":{"currencyCode":"USD","units":"1"}}`,
		},
		{
			// Postgres text cannot hold NUL, so the finished bill could never be stored.
			name: "NUL in the description", method: http.MethodPost, path: "/v1/bills/" + billID + "/line-items",
			body: `{"idempotencyKey":"k","description":"a\u0000b","amount":{"currencyCode":"USD","units":"1"}}`,
		},
		{
			name: "newline in the idempotency key", method: http.MethodPost, path: "/v1/bills/" + billID + "/line-items",
			body: `{"idempotencyKey":"k\n","description":"d","amount":{"currencyCode":"USD","units":"1"}}`,
		},
		{name: "page size over 200", method: http.MethodGet, path: "/v1/bills?pageSize=201"},
	}
}

func TestNewMux_RESTErrorsOmitEmptyFields(t *testing.T) {
	t.Parallel()

	_, srv := newTestServer(t)

	status, body := doREST(t, srv, http.MethodPost, "/v1/customers/"+customerID+"/bills",
		`{"currencyCode":"EUR","billingMonth":"2026-12"}`)

	assertStatus(t, http.StatusBadRequest, status)

	if strings.Contains(body, "null") {
		t.Errorf("error body has empty fields: %s", body)
	}

	for _, want := range []string{`/buf.validate.Violations"`, `"ruleId":"string.in"`, `"fieldName":"currency_code"`} {
		if !strings.Contains(strings.ReplaceAll(body, " ", ""), want) {
			t.Errorf("error body %s lacks %s", body, want)
		}
	}
}

func TestNewMux_RESTResponsesKeepEmptyFields(t *testing.T) {
	t.Parallel()

	billService, srv := newTestServer(t)
	billService.EXPECT().GetBill(gomock.Any(), gomock.Any()).
		Return(&feesv1.GetBillResponse{Bill: &feesv1.Bill{Id: billID}}, nil)

	_, body := doREST(t, srv, http.MethodGet, "/v1/bills/"+billID, "")

	for _, want := range []string{`"lineItemCount":"0"`, `"closedAt":null`} {
		if !strings.Contains(strings.ReplaceAll(body, " ", ""), want) {
			t.Errorf("response %s lacks %s: a successful response still shows every field", body, want)
		}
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

	response := sendREST(t, srv, method, path, body, nil)

	return response.status, response.body
}

func sendREST(t *testing.T, srv *httptest.Server, method, path, body string, header http.Header) restResponse {
	t.Helper()

	req, err := http.NewRequestWithContext(context.Background(), method, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatalf("building request: %v", err)
	}

	for key, values := range header {
		req.Header[key] = values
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

	return restResponse{status: res.StatusCode, header: res.Header, body: string(resBody)}
}

// errorReason returns the reason of the ErrorInfo in err, or "" when it has none.
func errorReason(err error) string {
	var connectErr *connect.Error
	if !errors.As(err, &connectErr) {
		return ""
	}

	for _, detail := range connectErr.Details() {
		if message, err := connectproto.UnmarshalErrorDetail(detail); err == nil {
			if info, ok := message.(*errdetails.ErrorInfo); ok {
				return info.GetReason()
			}
		}
	}

	return ""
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
