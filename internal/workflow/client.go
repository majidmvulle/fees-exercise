package workflow

import (
	"context"
	"errors"
	"fmt"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	sdkworkflow "go.temporal.io/sdk/workflow"

	feesv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/v1"
	workflowv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/workflow/v1"
)

//go:generate go tool mockgen -destination=mocks_temporal_client_test.go -package=workflow_test go.temporal.io/sdk/client Client,WorkflowUpdateHandle

var (
	// ErrNotRunning is returned when a bill's workflow isn't running: it never existed, or it closed the bill and
	// finished. The stored bill says which.
	ErrNotRunning = errors.New("bill workflow is not running")
	// ErrUnavailable is returned when the workflow didn't answer in time, typically because no worker is running, or
	// when Temporal itself can't be reached.
	ErrUnavailable = errors.New("bill workflow did not answer in time")
)

// Client starts and talks to bill workflows on a Temporal service.
type Client struct {
	temporal  client.Client
	taskQueue string
}

// NewClient returns a Client that runs bill workflows on taskQueue.
func NewClient(temporal client.Client, taskQueue string) *Client {
	return &Client{temporal: temporal, taskQueue: taskQueue}
}

// Register registers the bill workflow and its activities with a worker.
func Register(registry worker.Registry, store billStore, payments paymentProvider, rates exchangeRates) {
	registry.RegisterWorkflowWithOptions(BillWorkflow, sdkworkflow.RegisterOptions{Name: WorkflowName})
	registry.RegisterActivity(NewActivities(store, payments, rates))
}

// Initialise starts the bill's workflow if it isn't running and waits until the bill is stored.
//
// A workflow ID is never reused, so a bill whose workflow has finished is never opened again: that is ErrNotRunning,
// and the stored bill is the answer.
func (c *Client) Initialise(
	ctx context.Context, input *workflowv1.BillWorkflowInput,
) (*workflowv1.InitialiseResult, error) {
	start := c.temporal.NewWithStartWorkflowOperation(client.StartWorkflowOptions{
		ID:                       WorkflowID(input.GetBill().GetId()),
		TaskQueue:                c.taskQueue,
		WorkflowIDConflictPolicy: enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING,
		WorkflowIDReusePolicy:    enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
	}, WorkflowName, input)

	handle, err := c.temporal.UpdateWithStartWorkflow(ctx, client.UpdateWithStartWorkflowOptions{
		StartWorkflowOperation: start,
		UpdateOptions: client.UpdateWorkflowOptions{
			WorkflowID:   WorkflowID(input.GetBill().GetId()),
			UpdateName:   UpdateInitialise,
			WaitForStage: client.WorkflowUpdateStageCompleted,
		},
	})
	if err != nil {
		return nil, classify(err)
	}

	var result workflowv1.InitialiseResult
	if err := handle.Get(ctx, &result); err != nil {
		return nil, classify(err)
	}

	return &result, nil
}

// AddLineItem asks the bill's workflow to add a line item and waits for its answer.
func (c *Client) AddLineItem(
	ctx context.Context, request *feesv1.AddLineItemRequest,
) (*feesv1.AddLineItemResponse, error) {
	handle, err := c.temporal.UpdateWorkflow(ctx, client.UpdateWorkflowOptions{
		WorkflowID:   WorkflowID(request.GetBillId()),
		UpdateName:   UpdateAddLineItem,
		Args:         []any{request},
		WaitForStage: client.WorkflowUpdateStageCompleted,
	})
	if err != nil {
		return nil, classify(err)
	}

	var response feesv1.AddLineItemResponse
	if err := handle.Get(ctx, &response); err != nil {
		return nil, classify(err)
	}

	return &response, nil
}

// Close signals the bill's workflow to close the bill. It returns once the signal is delivered.
func (c *Client) Close(ctx context.Context, billID string) error {
	if err := c.temporal.SignalWorkflow(ctx, WorkflowID(billID), "", SignalClose, nil); err != nil {
		return classify(err)
	}

	return nil
}

// classify turns Temporal's errors into this package's. A rejection or failure from the workflow itself, a
// *temporal.ApplicationError, is returned as it is, so the caller can read its type.
func classify(err error) error {
	var (
		notFound       *serviceerror.NotFound
		alreadyStarted *serviceerror.WorkflowExecutionAlreadyStarted
		timedOut       *client.WorkflowUpdateServiceTimeoutOrCanceledError
		unreachable    *serviceerror.Unavailable
		deadline       *serviceerror.DeadlineExceeded
	)

	switch {
	case errors.As(err, &notFound), errors.As(err, &alreadyStarted):
		return fmt.Errorf("%w: %w", ErrNotRunning, err)
	case errors.As(err, &timedOut), errors.Is(err, context.DeadlineExceeded),
		errors.As(err, &unreachable), errors.As(err, &deadline):
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	default:
		return err
	}
}
