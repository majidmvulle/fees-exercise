// Package workflow holds the bill workflow: one Temporal workflow per bill, which accepts line items while the bill
// is open, closes it on request or when its period and grace period have passed, and charges the total.
package workflow

import (
	"time"

	"github.com/google/uuid"
	"go.temporal.io/sdk/workflow"

	"github.com/majidmvulle/fees-exercise/internal/models"
)

// Names the API uses to reach the workflow.
const (
	WorkflowName      = "Bill"
	UpdateInitialise  = "Initialise"
	UpdateAddLineItem = "AddLineItem"
	SignalClose       = "Close"
	QueryBill         = "Bill"
)

// Error types the workflow's Updates fail with, for the API to map to status codes.
const (
	// ErrorTypeBillNotReady: the bill's creation has not finished; retry shortly.
	ErrorTypeBillNotReady = "BillNotReady"
	// ErrorTypeBillClosed: the bill no longer accepts line items.
	ErrorTypeBillClosed = "BillClosed"
	// ErrorTypeInvalidLineItem: the amount has the wrong currency, is not positive, or would overflow the total.
	ErrorTypeInvalidLineItem = "InvalidLineItem"
	// ErrorTypeIdempotencyKeyReused: the key belongs to a line item with a different description or amount.
	ErrorTypeIdempotencyKeyReused = "IdempotencyKeyReused"
	// ErrorTypeTooManyLineItems: the bill holds as many line items as it may.
	ErrorTypeTooManyLineItems = "TooManyLineItems"
	// ErrorTypeStorageUnavailable: the change could not be stored, so it was not made; retry with the same key.
	ErrorTypeStorageUnavailable = "StorageUnavailable"
	// ErrorTypePaymentDeclined: the payment provider refused the charge.
	ErrorTypePaymentDeclined = "PaymentDeclined"
)

// Limit defaults, used when a BillInput leaves them zero.
const (
	DefaultMaxLineItems      = 5000
	DefaultChargeRetryWindow = 2 * time.Minute
)

// ActivityOptions configures how the workflow runs an activity.
type ActivityOptions = workflow.ActivityOptions

// Limits bound one bill. They are fixed into the workflow's input when the bill is created, so a configuration
// change never alters a bill already in flight.
type Limits struct {
	// MaxLineItems caps the line items on the bill, keeping its state within Temporal's payload limits.
	MaxLineItems int `json:"max_line_items"`
	// ChargeRetryWindow is how long a failing charge is retried before the bill is marked FAILED.
	ChargeRetryWindow time.Duration `json:"charge_retry_window"`
}

// BillInput starts the workflow. A new bill sets Bill and Limits; continue-as-new also carries the line items and
// whether the bill has been stored.
type BillInput struct {
	Bill      models.Bill       `json:"bill"`
	Limits    Limits            `json:"limits"`
	LineItems []models.LineItem `json:"line_items"`
	Recorded  bool              `json:"recorded"`
}

// InitialiseResult is the bill after Initialise. Created is false when the bill had already been stored by an
// earlier Initialise, which tells the API this CreateBill found an existing bill.
type InitialiseResult struct {
	Bill    models.Bill `json:"bill"`
	Created bool        `json:"created"`
}

// AddLineItemRequest is a fee to add to the bill. Repeating a request with the same IdempotencyKey returns the
// original line item instead of adding another.
type AddLineItemRequest struct {
	IdempotencyKey string       `json:"idempotency_key"`
	Description    string       `json:"description"`
	Amount         models.Money `json:"amount"`
}

// AddLineItemResult is the accepted line item and the bill that now includes it.
type AddLineItemResult struct {
	LineItem models.LineItem `json:"line_item"`
	Bill     models.Bill     `json:"bill"`
}

// WorkflowID returns the ID of the workflow that owns the bill.
func WorkflowID(billID uuid.UUID) string {
	return "bill-" + billID.String()
}

// withDefaults returns the limits with each zero value replaced by its default.
func (l Limits) withDefaults() Limits {
	if l.MaxLineItems <= 0 {
		l.MaxLineItems = DefaultMaxLineItems
	}

	if l.ChargeRetryWindow <= 0 {
		l.ChargeRetryWindow = DefaultChargeRetryWindow
	}

	return l
}
