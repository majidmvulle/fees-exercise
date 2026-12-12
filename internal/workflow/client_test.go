package workflow_test

import (
	"context"
	"errors"
	"testing"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.uber.org/mock/gomock"
	"google.golang.org/protobuf/proto"

	feesv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/v1"
	workflowv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/workflow/v1"
	"github.com/majidmvulle/fees-exercise/internal/workflow"
)

const taskQueue = "bills"

func TestClient_InitialiseStartsTheWorkflowAndWaitsForTheBill(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	temporalClient := NewMockClient(ctrl)
	handle := NewMockWorkflowUpdateHandle(ctrl)
	bill := newBill(t)
	input := &workflowv1.BillWorkflowInput{Bill: bill}
	want := &workflowv1.InitialiseResult{Bill: bill, Created: true}

	temporalClient.EXPECT().NewWithStartWorkflowOperation(client.StartWorkflowOptions{
		ID:                       workflow.WorkflowID(bill.GetId()),
		TaskQueue:                taskQueue,
		WorkflowIDConflictPolicy: enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING,
		WorkflowIDReusePolicy:    enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
	}, workflow.WorkflowName, input).Return(nil)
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
	request := &feesv1.AddLineItemRequest{BillId: "bill-1", IdempotencyKey: "fee-1"}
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
