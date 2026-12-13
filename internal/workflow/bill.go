// Package workflow holds the bill workflow: one Temporal workflow per bill, which holds the bill while it is open,
// accepts line items, closes it on request or when its period and grace period have passed, charges the total and
// stores the finished bill. Its inputs, results and state are the fees.v1 and fees.workflow.v1 protobuf messages.
package workflow

import (
	"time"

	"github.com/google/uuid"
	"go.temporal.io/sdk/temporal"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	feesv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/v1"
	workflowv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/workflow/v1"
)

// Names the API uses to reach the workflow.
const (
	WorkflowName      = "Bill"
	UpdateInitialise  = "Initialise"
	UpdateAddLineItem = "AddLineItem"
	SignalClose       = "Close"
	QueryBill         = "Bill"
	QueryLineItems    = "LineItems"
	// MemoBill is the memo field holding a copy of the bill, for listings read from Temporal's visibility.
	MemoBill = "bill"
)

// Error types the workflow's Updates fail with, for the API to map to status codes.
const (
	// ErrorTypeBillClosed: the bill no longer accepts line items.
	ErrorTypeBillClosed = "BillClosed"
	// ErrorTypePeriodNotStarted: the bill's billing period has not started, so it does not accept line items yet.
	ErrorTypePeriodNotStarted = "PeriodNotStarted"
	// ErrorTypeInvalidLineItem: the amount is not positive, is in a currency that cannot be converted, or would
	// overflow the total.
	ErrorTypeInvalidLineItem = "InvalidLineItem"
	// ErrorTypeIdempotencyKeyReused: the key belongs to a line item with a different description or amount.
	ErrorTypeIdempotencyKeyReused = "IdempotencyKeyReused"
	// ErrorTypeTooManyLineItems: the bill holds as many line items as it may.
	ErrorTypeTooManyLineItems = "TooManyLineItems"
	// ErrorTypeExchangeRateUnavailable: no exchange rate could be fetched for the fee's currency; retry with the same
	// key.
	ErrorTypeExchangeRateUnavailable = "ExchangeRateUnavailable"
	// ErrorTypePaymentDeclined: the payment provider refused the charge.
	ErrorTypePaymentDeclined = "PaymentDeclined"
)

// Limit defaults, used when a workflow input leaves a limit unset.
const (
	// DefaultMaxLineItems keeps a full bill's history well inside Temporal's limit of 51,200 events without
	// continue-as-new: an add takes about 7 events, or 13 when its fee is converted.
	DefaultMaxLineItems      = 2500
	DefaultChargeRetryWindow = 2 * time.Minute
	// DefaultMaxLineItemsBytes leaves room under Temporal's 2 MB payload limit for the bill in the StoreBill input.
	DefaultMaxLineItemsBytes = 1_500_000
)

// Search attributes the bill workflow sets, so ListBills can find bills whose workflows are running. They must be
// registered with the Temporal namespace; `make temporal` registers them on the dev server.
var (
	SearchAttributeCustomerID   = temporal.NewSearchAttributeKeyKeyword("CustomerId")
	SearchAttributeCurrencyCode = temporal.NewSearchAttributeKeyKeyword("CurrencyCode")
	// SearchAttributeBillStatus holds the bill status's key option, such as "open".
	SearchAttributeBillStatus = temporal.NewSearchAttributeKeyKeyword("BillStatus")
)

// billIDNamespace scopes the UUIDv5 bill IDs to this service, so the same customer and period hash to an ID that no
// other system derives. Changing it would re-key every bill.
var billIDNamespace = uuid.MustParse("6f1c6e0e-5b7e-4c55-9a43-6d0f4d2c8a91")

// BillID returns the ID of a customer's bill for the period starting at periodStart. It is a UUIDv5, so the same
// customer and period always give the same ID: a bill can be addressed without a lookup, and creating it twice is
// detectable. The currency is not part of it: a customer has one bill per period, and fees in other currencies are
// converted into the bill's.
func BillID(customerID string, periodStart time.Time) string {
	name := customerID + "\x00" + periodStart.UTC().Format(time.RFC3339Nano)

	return uuid.NewSHA1(billIDNamespace, []byte(name)).String()
}

// WorkflowID returns the ID of the workflow that owns the bill.
func WorkflowID(billID string) string {
	return "bill-" + billID
}

// limitsWithDefaults returns the limits with each unset value replaced by its default.
func limitsWithDefaults(limits *workflowv1.Limits) *workflowv1.Limits {
	withDefaults := &workflowv1.Limits{
		MaxLineItems:      limits.GetMaxLineItems(),
		ChargeRetryWindow: limits.GetChargeRetryWindow(),
		MaxLineItemsBytes: limits.GetMaxLineItemsBytes(),
	}

	if withDefaults.GetMaxLineItems() <= 0 {
		withDefaults.MaxLineItems = DefaultMaxLineItems
	}

	if withDefaults.GetMaxLineItemsBytes() <= 0 {
		withDefaults.MaxLineItemsBytes = DefaultMaxLineItemsBytes
	}

	if withDefaults.GetChargeRetryWindow().AsDuration() <= 0 {
		withDefaults.ChargeRetryWindow = durationpb.New(DefaultChargeRetryWindow)
	}

	return withDefaults
}

// statusKey returns the key option of the bill's status, as the BillStatus search attribute holds it.
func statusKey(bill *feesv1.Bill) string {
	status := bill.GetStatus()
	key, _ := proto.GetExtension(status.Descriptor().Values().ByNumber(status.Number()).Options(), feesv1.E_Key).(string)

	return key
}
