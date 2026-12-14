package handler

import (
	"context"
	"errors"
	"log/slog"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"go.temporal.io/sdk/temporal"
	"google.golang.org/genproto/googleapis/rpc/errdetails"

	"github.com/majidmvulle/fees-exercise/internal/pagetoken"
	"github.com/majidmvulle/fees-exercise/internal/repository"
	"github.com/majidmvulle/fees-exercise/internal/workflow"
)

const (
	// errorDomain is the ErrorInfo domain of every error this service reports.
	errorDomain = "fees.majidmvulle"
	// metadataBillID is the ErrorInfo metadata key naming the bill an error is about.
	metadataBillID = "bill_id"
)

// Reasons in ErrorInfo. Clients branch on these, never on messages, so they are part of the contract.
const (
	ReasonBillNotFound            = "BILL_NOT_FOUND"
	ReasonBillExists              = "BILL_EXISTS"
	ReasonBillClosed              = "BILL_CLOSED"
	ReasonPeriodNotStarted        = "PERIOD_NOT_STARTED"
	ReasonPeriodNotEnded          = "PERIOD_NOT_ENDED"
	ReasonInvalidLineItem         = "INVALID_LINE_ITEM"
	ReasonIdempotencyKeyReused    = "IDEMPOTENCY_KEY_REUSED"
	ReasonIdempotencyKeyMismatch  = "IDEMPOTENCY_KEY_MISMATCH"
	ReasonTooManyLineItems        = "TOO_MANY_LINE_ITEMS"
	ReasonInvalidPageToken        = "INVALID_PAGE_TOKEN"
	ReasonInvalidPeriod           = "INVALID_PERIOD"
	ReasonExchangeRateUnavailable = "EXCHANGE_RATE_UNAVAILABLE"
	ReasonWorkflowUnavailable     = "WORKFLOW_UNAVAILABLE"
)

// workflowRejections maps the bill workflow's error types to what the client sees.
var workflowRejections = map[string]workflowRejection{
	workflow.ErrorTypeBillClosed:              {connect.CodeFailedPrecondition, ReasonBillClosed},
	workflow.ErrorTypePeriodNotStarted:        {connect.CodeFailedPrecondition, ReasonPeriodNotStarted},
	workflow.ErrorTypeInvalidLineItem:         {connect.CodeInvalidArgument, ReasonInvalidLineItem},
	workflow.ErrorTypeIdempotencyKeyReused:    {connect.CodeAlreadyExists, ReasonIdempotencyKeyReused},
	workflow.ErrorTypeTooManyLineItems:        {connect.CodeFailedPrecondition, ReasonTooManyLineItems},
	workflow.ErrorTypeExchangeRateUnavailable: {connect.CodeUnavailable, ReasonExchangeRateUnavailable},
}

// workflowRejection is the Connect code and reason for an error type the bill workflow reports.
type workflowRejection struct {
	code   connect.Code
	reason string
}

// newError returns a Connect error carrying an ErrorInfo with reason and the given metadata.
func newError(code connect.Code, reason, message string, metadata map[string]string) *connect.Error {
	connectErr := connect.NewError(code, message)

	detail, err := connectproto.NewErrorDetail(&errdetails.ErrorInfo{
		Reason: reason, Domain: errorDomain, Metadata: metadata,
	})
	if err != nil {
		// Marshalling an ErrorInfo cannot fail; without the detail the code still tells the client what happened.
		return connectErr
	}

	return connectErr.WithDetail(detail)
}

// billNotFound is the error for a bill that doesn't exist.
func billNotFound(billID string) *connect.Error {
	return newError(connect.CodeNotFound, ReasonBillNotFound, "the bill does not exist", map[string]string{
		metadataBillID: billID,
	})
}

// billClosed is the error for a change asked of a closed bill.
func billClosed(billID string) *connect.Error {
	return newError(connect.CodeFailedPrecondition, ReasonBillClosed, "the bill is closed", map[string]string{
		metadataBillID: billID,
	})
}

// periodNotEnded is the error for a close asked of a bill before its month has ended.
func periodNotEnded(billID string) *connect.Error {
	return newError(connect.CodeFailedPrecondition, ReasonPeriodNotEnded, "the bill's month has not ended",
		map[string]string{metadataBillID: billID})
}

// idempotencyKeyReused is the error for an idempotency key the bill already holds for a different line item.
func idempotencyKeyReused(billID string) *connect.Error {
	return newError(connect.CodeAlreadyExists, ReasonIdempotencyKeyReused,
		"the idempotency key was already used for a different line item", map[string]string{metadataBillID: billID})
}

// IdempotencyKeyMismatch is the error for an AddLineItem whose Idempotency-Key header and idempotency_key differ.
func IdempotencyKeyMismatch() *connect.Error {
	return newError(connect.CodeInvalidArgument, ReasonIdempotencyKeyMismatch,
		"the Idempotency-Key header and the request's idempotency_key differ", nil)
}

// fromWorkflow returns what the client sees for an error from a bill workflow.
func fromWorkflow(ctx context.Context, err error) *connect.Error {
	var appErr *temporal.ApplicationError
	if errors.As(err, &appErr) {
		if rejection, known := workflowRejections[appErr.Type()]; known {
			return newError(rejection.code, rejection.reason, appErr.Message(), nil)
		}
	}

	if errors.Is(err, workflow.ErrUnavailable) {
		return newError(connect.CodeUnavailable, ReasonWorkflowUnavailable,
			"the bill did not answer in time; retry with the same request", nil)
	}

	return internal(ctx, "bill workflow call failed", err)
}

// fromRead returns what the client sees for an error reading a bill, from Postgres or from its workflow.
func fromRead(ctx context.Context, billID string, err error) *connect.Error {
	switch {
	case errors.Is(err, repository.ErrNotFound):
		return billNotFound(billID)
	case errors.Is(err, pagetoken.ErrInvalid):
		return newError(connect.CodeInvalidArgument, ReasonInvalidPageToken, "the page token is not valid here", nil)
	case errors.Is(err, workflow.ErrUnavailable):
		return fromWorkflow(ctx, err)
	default:
		return internal(ctx, "reading the bill failed", err)
	}
}

// internal logs an unexpected error and returns an INTERNAL error that reveals nothing of it.
func internal(ctx context.Context, what string, err error) *connect.Error {
	slog.ErrorContext(ctx, what, "error", err)

	return connect.NewError(connect.CodeInternal, "internal error")
}
