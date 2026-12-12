package models

import (
	"time"

	"github.com/google/uuid"
)

// Bill lifecycle states. A bill is OPEN, then CLOSED for good; what happened to the payment is ChargeStatus.
const (
	BillStatusOpen   BillStatus = "OPEN"
	BillStatusClosed BillStatus = "CLOSED"
)

// Charge outcomes. A bill has no charge status while it is open; it becomes PENDING when the bill closes, then
// SUCCEEDED or FAILED.
const (
	ChargeStatusNone      ChargeStatus = ""
	ChargeStatusPending   ChargeStatus = "PENDING"
	ChargeStatusSucceeded ChargeStatus = "SUCCEEDED"
	ChargeStatusFailed    ChargeStatus = "FAILED"
)

// What closed a bill.
const (
	CloseReasonNone        CloseReason = ""
	CloseReasonRequested   CloseReason = "REQUESTED"
	CloseReasonPeriodEnded CloseReason = "PERIOD_ENDED"
)

// billIDNamespace scopes the UUIDv5 bill IDs to this service, so the same customer and period hash to an ID that
// no other system derives. Changing it would re-key every bill.
var billIDNamespace = uuid.MustParse("6f1c6e0e-5b7e-4c55-9a43-6d0f4d2c8a91")

// BillStatus is a bill's lifecycle state.
type BillStatus string

// ChargeStatus is the outcome of charging a closed bill's total.
type ChargeStatus string

// CloseReason records what closed a bill.
type CloseReason string

// Bill accrues one customer's fees for one billing period, in one currency.
type Bill struct {
	ID               uuid.UUID     `json:"id"`
	CustomerID       string        `json:"customer_id"`
	Currency         Currency      `json:"currency"`
	Status           BillStatus    `json:"status"`
	PeriodStart      time.Time     `json:"period_start"`
	PeriodEnd        time.Time     `json:"period_end"`
	CloseGracePeriod time.Duration `json:"close_grace_period"`
	Total            Money         `json:"total"`
	// LineItemCount also versions the total: each accepted line item raises both together, so storage keeps the
	// total from the highest count it has seen.
	LineItemCount     int64        `json:"line_item_count"`
	CloseReason       CloseReason  `json:"close_reason"`
	CreatedAt         time.Time    `json:"created_at"`
	ClosedAt          time.Time    `json:"closed_at"`
	ChargeStatus      ChargeStatus `json:"charge_status"`
	ChargeCompletedAt time.Time    `json:"charge_completed_at"`
}

// LineItem is one fee on a bill.
type LineItem struct {
	ID             uuid.UUID `json:"id"`
	BillID         uuid.UUID `json:"bill_id"`
	IdempotencyKey string    `json:"idempotency_key"`
	Description    string    `json:"description"`
	Amount         Money     `json:"amount"`
	CreatedAt      time.Time `json:"created_at"`
}

// BillID returns the ID of a customer's bill for the period starting at periodStart. It is a UUIDv5, so the same
// customer and period always give the same ID: a bill can be addressed without a lookup, and creating it twice is
// detectable.
func BillID(customerID string, periodStart time.Time) uuid.UUID {
	return uuid.NewSHA1(billIDNamespace, []byte(customerID+"\x00"+periodStart.UTC().Format(time.RFC3339Nano)))
}

// CloseAt returns when the bill closes by itself if no one closes it first: the end of its period plus its grace
// period.
func (b Bill) CloseAt() time.Time {
	return b.PeriodEnd.Add(b.CloseGracePeriod)
}
