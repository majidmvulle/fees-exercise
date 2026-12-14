package workflow_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	querypb "go.temporal.io/api/query/v1"
	"go.temporal.io/api/serviceerror"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.uber.org/mock/gomock"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	feesv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/v1"
	workflowv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/workflow/v1"
	"github.com/majidmvulle/fees-exercise/internal/pagetoken"
	"github.com/majidmvulle/fees-exercise/internal/workflow"
)

const taskQueue = "bills"

// encoded is a query result holding a protobuf message.
type encoded struct{ value proto.Message }

func (e encoded) HasValue() bool { return e.value != nil }

func (e encoded) Get(valuePtr any) error {
	target, ok := valuePtr.(proto.Message)
	if !ok {
		return errors.New("Get was not given a protobuf message")
	}

	proto.Merge(target, e.value)

	return nil
}

func TestClient_InitialiseStartsTheWorkflowAndWaitsForTheBill(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	temporalClient := NewMockClient(ctrl)
	handle := NewMockWorkflowUpdateHandle(ctrl)
	bill := newBill(t)
	input := &workflowv1.BillWorkflowInput{Bill: bill}
	want := &workflowv1.InitialiseResult{Bill: bill, Created: true}

	wantAttributes := temporal.NewSearchAttributes(
		workflow.SearchAttributeCustomerID.ValueSet(customerID),
		workflow.SearchAttributeCurrencyCode.ValueSet(usd),
		workflow.SearchAttributeBillStatus.ValueSet("open"),
	)

	temporalClient.EXPECT().NewWithStartWorkflowOperation(gomock.Cond(func(value any) bool {
		options, ok := value.(client.StartWorkflowOptions)
		memo, _ := options.Memo[workflow.MemoBill].(proto.Message)

		return ok && options.ID == workflow.WorkflowID(bill.GetId()) && options.TaskQueue == taskQueue &&
			options.WorkflowIDConflictPolicy == enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING &&
			options.WorkflowIDReusePolicy == enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE &&
			proto.Equal(memo, bill) && reflect.DeepEqual(options.TypedSearchAttributes, wantAttributes)
	}), workflow.WorkflowName, input).Return(nil)
	temporalClient.EXPECT().UpdateWithStartWorkflow(gomock.Any(), gomock.Cond(func(options any) bool {
		update, ok := options.(client.UpdateWithStartWorkflowOptions)

		return ok && update.UpdateOptions.UpdateName == workflow.UpdateInitialise &&
			update.UpdateOptions.WaitForStage == client.WorkflowUpdateStageCompleted
	})).Return(handle, nil)
	handle.EXPECT().Get(gomock.Any(), gomock.Any()).DoAndReturn(fillWith(want))

	got, err := workflow.NewClient(temporalClient, taskQueue).Initialise(t.Context(), input)
	if err != nil {
		t.Fatalf("Initialise: %v", err)
	}

	if !proto.Equal(got, want) {
		t.Errorf("Initialise = %v, want %v", got, want)
	}
}

func TestClient_AddLineItemWaitsForTheUpdate(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	temporalClient := NewMockClient(ctrl)
	handle := NewMockWorkflowUpdateHandle(ctrl)
	request := &feesv1.AddLineItemRequest{BillId: "bill-1", IdempotencyKey: firstFee}
	want := &feesv1.AddLineItemResponse{LineItem: &feesv1.LineItem{Id: "item-1"}}

	temporalClient.EXPECT().UpdateWorkflow(gomock.Any(), client.UpdateWorkflowOptions{
		WorkflowID:   workflow.WorkflowID("bill-1"),
		UpdateName:   workflow.UpdateAddLineItem,
		Args:         []any{request},
		WaitForStage: client.WorkflowUpdateStageCompleted,
	}).Return(handle, nil)
	handle.EXPECT().Get(gomock.Any(), gomock.Any()).DoAndReturn(fillWith(want))

	got, err := workflow.NewClient(temporalClient, taskQueue).AddLineItem(t.Context(), request)
	if err != nil {
		t.Fatalf("AddLineItem: %v", err)
	}

	if !proto.Equal(got, want) {
		t.Errorf("AddLineItem = %v, want %v", got, want)
	}
}

func TestClient_CloseSignalsTheWorkflow(t *testing.T) {
	t.Parallel()

	temporalClient := NewMockClient(gomock.NewController(t))
	temporalClient.EXPECT().SignalWorkflow(gomock.Any(), workflow.WorkflowID("bill-1"), "", workflow.SignalClose, nil).
		Return(nil)

	if err := workflow.NewClient(temporalClient, taskQueue).Close(t.Context(), "bill-1"); err != nil {
		t.Errorf("Close: %v", err)
	}
}

func TestClient_BillQueriesTheRunningWorkflow(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	temporalClient := NewMockClient(ctrl)
	bill := newBill(t)

	temporalClient.EXPECT().QueryWorkflowWithOptions(gomock.Any(), &client.QueryWorkflowWithOptionsRequest{
		WorkflowID:           workflow.WorkflowID(bill.GetId()),
		QueryType:            workflow.QueryBill,
		QueryRejectCondition: enumspb.QUERY_REJECT_CONDITION_NOT_OPEN,
	}).Return(&client.QueryWorkflowWithOptionsResponse{QueryResult: encoded{bill}}, nil)

	got, err := workflow.NewClient(temporalClient, taskQueue).Bill(t.Context(), bill.GetId())
	if err != nil || !proto.Equal(got, bill) {
		t.Errorf("Bill = %v, %v; want %v", got, err, bill)
	}
}

func TestClient_BillOfAFinishedWorkflowIsNotRunning(t *testing.T) {
	t.Parallel()

	temporalClient := NewMockClient(gomock.NewController(t))
	temporalClient.EXPECT().QueryWorkflowWithOptions(gomock.Any(), gomock.Any()).Return(
		&client.QueryWorkflowWithOptionsResponse{
			QueryRejected: &querypb.QueryRejected{Status: enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED},
		}, nil)

	_, err := workflow.NewClient(temporalClient, taskQueue).Bill(t.Context(), "bill-1")
	if !errors.Is(err, workflow.ErrNotRunning) {
		t.Errorf("Bill error = %v, want %v", err, workflow.ErrNotRunning)
	}
}

func TestClient_ListLineItemsPagesWithTheStoredTokens(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	temporalClient := NewMockClient(ctrl)
	bill := newBill(t)
	created := timestamppb.New(startTime)
	last := &feesv1.LineItem{Id: "0194f2a0-0000-7000-8000-000000000002", CreatedAt: created}
	filters := pagetoken.ForLineItems(bill.GetId())
	after := pagetoken.After(filters, created, "0194f2a0-0000-7000-8000-000000000001")

	temporalClient.EXPECT().QueryWorkflowWithOptions(gomock.Any(), gomock.Cond(func(value any) bool {
		request, ok := value.(*client.QueryWorkflowWithOptionsRequest)
		if !ok || request.QueryType != workflow.QueryLineItems || len(request.Args) != 1 {
			return false
		}

		want := &workflowv1.LineItemsQuery{AfterTime: created, AfterId: after.GetAfterId(), PageSize: 1}
		query, _ := request.Args[0].(proto.Message)

		return proto.Equal(query, want)
	})).Return(&client.QueryWorkflowWithOptionsResponse{
		QueryResult: encoded{&workflowv1.LineItemsPage{LineItems: []*feesv1.LineItem{last}, More: true}},
	}, nil)

	request := &feesv1.ListBillLineItemsRequest{BillId: bill.GetId(), PageToken: pagetoken.Encode(after)}

	got, err := workflow.NewClient(temporalClient, taskQueue).ListLineItems(t.Context(), request, 1)
	if err != nil {
		t.Fatalf("ListLineItems: %v", err)
	}

	if want := pagetoken.Encode(pagetoken.After(filters, created, last.GetId())); got.GetNextPageToken() != want {
		t.Errorf("next_page_token = %q, want the token after the last line item, %q", got.GetNextPageToken(), want)
	}
}

func TestClient_ListRunningBillsReadsVisibility(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	temporalClient := NewMockClient(ctrl)
	bill := newBill(t)

	payload, err := converter.GetDefaultDataConverter().ToPayload(bill)
	if err != nil {
		t.Fatalf("encoding the memo: %v", err)
	}

	temporalClient.EXPECT().ListWorkflow(gomock.Any(), &workflowservice.ListWorkflowExecutionsRequest{
		Query: "WorkflowType = 'Bill' AND ExecutionStatus = 'Running' AND CustomerId = 'cust_42' AND " +
			"BillStatus = 'open' AND CurrencyCode = 'USD'",
		PageSize:      10,
		NextPageToken: []byte("page-2"),
	}).Return(&workflowservice.ListWorkflowExecutionsResponse{
		Executions: []*workflowpb.WorkflowExecutionInfo{
			{Memo: &commonpb.Memo{Fields: map[string]*commonpb.Payload{workflow.MemoBill: payload}}},
		},
		NextPageToken: []byte("page-3"),
	}, nil)

	request := &feesv1.ListBillsRequest{
		CustomerId: customerID, Status: feesv1.BillStatus_BILL_STATUS_OPEN, CurrencyCode: usd,
	}

	bills, next, err := workflow.NewClient(temporalClient, taskQueue).ListRunningBills(t.Context(), request,
		[]byte("page-2"), 10)
	if err != nil {
		t.Fatalf("ListRunningBills: %v", err)
	}

	if len(bills) != 1 || !proto.Equal(bills[0], bill) || string(next) != "page-3" {
		t.Errorf("ListRunningBills = %v, %q; want the memo's bill and Temporal's next page token", bills, next)
	}
}

func TestClient_ListRunningBillsReadsAMemoWithFieldsItDoesNotKnow(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	temporalClient := NewMockClient(ctrl)
	bill := newBill(t)

	// A newer build added a field to Bill.
	memo := &commonpb.Memo{Fields: map[string]*commonpb.Payload{workflow.MemoBill: withUnknownField(t, bill)}}
	response := &workflowservice.ListWorkflowExecutionsResponse{
		Executions: []*workflowpb.WorkflowExecutionInfo{{Memo: memo}},
	}
	temporalClient.EXPECT().ListWorkflow(gomock.Any(), gomock.Any()).Return(response, nil)

	bills, _, err := workflow.NewClient(temporalClient, taskQueue).ListRunningBills(t.Context(),
		&feesv1.ListBillsRequest{}, nil, 10)
	if err != nil {
		t.Fatalf("ListRunningBills: %v", err)
	}

	if len(bills) != 1 || !proto.Equal(bills[0], bill) {
		t.Errorf("ListRunningBills = %v, want the memo's bill", bills)
	}
}

func TestClient_DescribeReadsTheMemoOfARunningBill(t *testing.T) {
	t.Parallel()

	bill := newBill(t)

	payload, err := workflow.DataConverter().ToPayload(bill)
	if err != nil {
		t.Fatalf("encoding the memo: %v", err)
	}

	tests := []struct {
		name    string
		status  enumspb.WorkflowExecutionStatus
		want    *feesv1.Bill
		wantErr error
	}{
		{name: "running", status: enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING, want: bill},
		{name: "finished", status: enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED, wantErr: workflow.ErrNotRunning},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			temporalClient := NewMockClient(gomock.NewController(t))
			temporalClient.EXPECT().DescribeWorkflow(gomock.Any(), workflow.WorkflowID("bill-1"), "").
				Return(&client.WorkflowExecutionDescription{RawResponse: &workflowservice.DescribeWorkflowExecutionResponse{
					WorkflowExecutionInfo: &workflowpb.WorkflowExecutionInfo{
						Status: tt.status,
						Memo:   &commonpb.Memo{Fields: map[string]*commonpb.Payload{workflow.MemoBill: payload}},
					},
				}}, nil)

			got, err := workflow.NewClient(temporalClient, taskQueue).Describe(t.Context(), "bill-1")
			if !errors.Is(err, tt.wantErr) || !proto.Equal(got, tt.want) {
				t.Errorf("Describe = %v, %v; want %v, %v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}

func TestClient_DescribeOfAMissingBillIsNotRunning(t *testing.T) {
	t.Parallel()

	temporalClient := NewMockClient(gomock.NewController(t))
	temporalClient.EXPECT().DescribeWorkflow(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nil, serviceerror.NewNotFound("workflow not found"))

	_, err := workflow.NewClient(temporalClient, taskQueue).Describe(t.Context(), "bill-1")
	if !errors.Is(err, workflow.ErrNotRunning) {
		t.Errorf("Describe error = %v, want %v", err, workflow.ErrNotRunning)
	}
}

func TestClient_ClassifiesTemporalErrors(t *testing.T) {
	t.Parallel()

	rejected := temporal.NewApplicationError("the bill is closed", workflow.ErrorTypeBillClosed)

	tests := []struct {
		name string
		err  error
		want error
	}{
		{"no such workflow", serviceerror.NewNotFound("workflow not found"), workflow.ErrNotRunning},
		{
			"finished workflow", serviceerror.NewWorkflowExecutionAlreadyStarted("already started", "", ""),
			workflow.ErrNotRunning,
		},
		{"timed out", &client.WorkflowUpdateServiceTimeoutOrCanceledError{}, workflow.ErrUnavailable},
		{"deadline", context.DeadlineExceeded, workflow.ErrUnavailable},
		{"Temporal unreachable", serviceerror.NewUnavailable("connection refused"), workflow.ErrUnavailable},
		{"Temporal deadline", serviceerror.NewDeadlineExceeded("deadline exceeded"), workflow.ErrUnavailable},
		{
			"Temporal throttling", serviceerror.NewResourceExhausted(enumspb.RESOURCE_EXHAUSTED_CAUSE_CONCURRENT_LIMIT,
				"limit on number of concurrent in-flight updates has been reached"), workflow.ErrUnavailable,
		},
		{"cancelled", context.Canceled, workflow.ErrUnavailable},
		{"rejected by the workflow", rejected, rejected},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			temporalClient := NewMockClient(gomock.NewController(t))
			temporalClient.EXPECT().SignalWorkflow(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(tt.err)

			err := workflow.NewClient(temporalClient, taskQueue).Close(t.Context(), "bill-1")
			if !errors.Is(err, tt.want) {
				t.Errorf("Close error = %v, want %v", err, tt.want)
			}
		})
	}
}

// fillWith returns a WorkflowUpdateHandle.Get implementation that decodes result into the caller's value.
func fillWith(result proto.Message) func(context.Context, any) error {
	return func(_ context.Context, valuePtr any) error {
		target, ok := valuePtr.(proto.Message)
		if !ok {
			return errors.New("Get was not given a protobuf message")
		}

		proto.Merge(target, result)

		return nil
	}
}
