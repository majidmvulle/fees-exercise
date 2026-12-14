package workflow

import (
	"context"
	"errors"
	"fmt"
	"strings"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	sdkworkflow "go.temporal.io/sdk/workflow"

	feesv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/v1"
	workflowv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/workflow/v1"
	"github.com/majidmvulle/fees-exercise/internal/pagetoken"
)

//go:generate go tool mockgen -destination=mocks_temporal_client_test.go -package=workflow_test go.temporal.io/sdk/client Client,WorkflowUpdateHandle

var (
	// ErrNotRunning is returned when a bill's workflow isn't running: it never existed, or it finished and stored the
	// bill. The stored bill says which.
	ErrNotRunning = errors.New("bill workflow is not running")
	// ErrUnavailable is returned when the workflow didn't answer in time, typically because no worker is running, when
	// Temporal can't be reached or is throttling, or when the call was cancelled. A retry may succeed.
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

// Initialise starts the bill's workflow if it isn't running and returns the bill it holds.
//
// A workflow ID is never reused, so a bill whose workflow has finished is never opened again: that is ErrNotRunning,
// and the stored bill is the answer.
func (c *Client) Initialise(
	ctx context.Context, input *workflowv1.BillWorkflowInput,
) (*workflowv1.InitialiseResult, error) {
	bill := input.GetBill()
	start := c.temporal.NewWithStartWorkflowOperation(client.StartWorkflowOptions{
		ID:                       WorkflowID(bill.GetId()),
		TaskQueue:                c.taskQueue,
		WorkflowIDConflictPolicy: enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING,
		WorkflowIDReusePolicy:    enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
		Memo:                     map[string]any{MemoBill: bill},
		TypedSearchAttributes: temporal.NewSearchAttributes(
			SearchAttributeCustomerID.ValueSet(bill.GetCustomerId()),
			SearchAttributeCurrencyCode.ValueSet(bill.GetCurrencyCode()),
			SearchAttributeBillStatus.ValueSet(statusKey(bill)),
		),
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

// Bill returns the bill as its running workflow holds it, or ErrNotRunning once the workflow has finished.
func (c *Client) Bill(ctx context.Context, billID string) (*feesv1.Bill, error) {
	var bill feesv1.Bill
	if err := c.query(ctx, billID, QueryBill, &bill); err != nil {
		return nil, err
	}

	return &bill, nil
}

// ListLineItems returns one page of the line items of a bill whose workflow is running, or ErrNotRunning once it has
// finished. Its page tokens are those of the stored line items, so a listing continues there once the bill is stored.
func (c *Client) ListLineItems(
	ctx context.Context, request *feesv1.ListBillLineItemsRequest, pageSize int32,
) (*feesv1.ListBillLineItemsResponse, error) {
	filters := pagetoken.ForLineItems(request.GetBillId())

	token, err := pagetoken.Decode(request.GetPageToken(), filters)
	if err != nil {
		return nil, fmt.Errorf("decoding the page token: %w", err)
	}

	query := &workflowv1.LineItemsQuery{AfterTime: token.GetAfterTime(), AfterId: token.GetAfterId(), PageSize: pageSize}

	var page workflowv1.LineItemsPage
	if err := c.query(ctx, request.GetBillId(), QueryLineItems, &page, query); err != nil {
		return nil, err
	}

	response := &feesv1.ListBillLineItemsResponse{LineItems: page.GetLineItems()}
	if items := page.GetLineItems(); page.GetMore() && len(items) > 0 {
		last := items[len(items)-1]
		response.NextPageToken = pagetoken.Encode(pagetoken.After(filters, last.GetCreatedAt(), last.GetId()))
	}

	return response, nil
}

// ListRunningBills returns one page of the bills whose workflows are running and match the request's filters, read
// from Temporal's visibility store, and the token of the next page, nil on the last. Visibility lags the workflows by
// up to about a second.
func (c *Client) ListRunningBills(
	ctx context.Context, request *feesv1.ListBillsRequest, pageToken []byte, pageSize int32,
) ([]*feesv1.Bill, []byte, error) {
	response, err := c.temporal.ListWorkflow(ctx, &workflowservice.ListWorkflowExecutionsRequest{
		Query:         runningBillsQuery(request),
		PageSize:      pageSize,
		NextPageToken: pageToken,
	})
	if err != nil {
		return nil, nil, classify(err)
	}

	bills := make([]*feesv1.Bill, 0, len(response.GetExecutions()))

	for _, execution := range response.GetExecutions() {
		bill, err := memoBill(execution)
		if err != nil {
			return nil, nil, err
		}

		bills = append(bills, bill)
	}

	return bills, response.GetNextPageToken(), nil
}

// Describe returns the bill as its running workflow last recorded it in the memo, or ErrNotRunning once the workflow
// has finished. Temporal answers it without a worker.
func (c *Client) Describe(ctx context.Context, billID string) (*feesv1.Bill, error) {
	description, err := c.temporal.DescribeWorkflow(ctx, WorkflowID(billID), "")
	if err != nil {
		return nil, classify(err)
	}

	execution := description.RawResponse.GetWorkflowExecutionInfo()
	if execution.GetStatus() != enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING {
		return nil, ErrNotRunning
	}

	return memoBill(execution)
}

// memoBill decodes the bill a workflow keeps in its memo.
func memoBill(execution *workflowpb.WorkflowExecutionInfo) (*feesv1.Bill, error) {
	var bill feesv1.Bill

	payload := execution.GetMemo().GetFields()[MemoBill]
	if err := dataConverter.FromPayload(payload, &bill); err != nil {
		return nil, fmt.Errorf("decoding the bill of workflow %s: %w", execution.GetExecution().GetWorkflowId(), err)
	}

	return &bill, nil
}

// runningBillsQuery returns the visibility query for running bill workflows matching the request's filters. The
// values are safe to quote as they are: protovalidate allows only letters, digits, '_' and '-' in a customer ID, and a
// fixed set of currencies.
func runningBillsQuery(request *feesv1.ListBillsRequest) string {
	conditions := []string{
		fmt.Sprintf("WorkflowType = '%s'", WorkflowName),
		"ExecutionStatus = 'Running'",
	}

	if customerID := request.GetCustomerId(); customerID != "" {
		conditions = append(conditions, fmt.Sprintf("%s = '%s'", SearchAttributeCustomerID.GetName(), customerID))
	}

	if request.GetStatus() != feesv1.BillStatus_BILL_STATUS_UNSPECIFIED {
		status := statusKey(&feesv1.Bill{Status: request.GetStatus()})
		conditions = append(conditions, fmt.Sprintf("%s = '%s'", SearchAttributeBillStatus.GetName(), status))
	}

	if currency := request.GetCurrencyCode(); currency != "" {
		conditions = append(conditions, fmt.Sprintf("%s = '%s'", SearchAttributeCurrencyCode.GetName(), currency))
	}

	return strings.Join(conditions, " AND ")
}

// query runs a Query on the bill's running workflow. A workflow that has finished is rejected by the server without
// replaying its history, as ErrNotRunning.
func (c *Client) query(ctx context.Context, billID, queryType string, result any, args ...any) error {
	response, err := c.temporal.QueryWorkflowWithOptions(ctx, &client.QueryWorkflowWithOptionsRequest{
		WorkflowID:           WorkflowID(billID),
		QueryType:            queryType,
		Args:                 args,
		QueryRejectCondition: enumspb.QUERY_REJECT_CONDITION_NOT_OPEN,
	})
	if err != nil {
		return classify(err)
	}

	if rejected := response.QueryRejected; rejected != nil {
		return fmt.Errorf("%w: the workflow is %s", ErrNotRunning, rejected.GetStatus())
	}

	if err := response.QueryResult.Get(result); err != nil {
		return fmt.Errorf("decoding the %s query result: %w", queryType, err)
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
		exhausted      *serviceerror.ResourceExhausted
	)

	switch {
	case errors.As(err, &notFound), errors.As(err, &alreadyStarted):
		return fmt.Errorf("%w: %w", ErrNotRunning, err)
	case errors.As(err, &timedOut), errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled),
		errors.As(err, &unreachable), errors.As(err, &deadline), errors.As(err, &exhausted):
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	default:
		return err
	}
}
