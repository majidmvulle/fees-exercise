package payment

import (
	"context"
	"errors"
	"strings"
	"sync"

	feesv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/v1"
	"github.com/majidmvulle/fees-exercise/internal/workflow"
)

const (
	// DeclinedPrefix marks customers whose charges are declined: the bill's charge fails at once.
	DeclinedPrefix = "decline_"
	// UnavailablePrefix marks customers whose charges fail transiently FlakyFailures times per bill, then succeed.
	UnavailablePrefix = "flaky_"
	// FlakyFailures is how many times a charge for an UnavailablePrefix customer fails before it succeeds.
	FlakyFailures = 2
)

// errProviderUnavailable is the transient failure the fake reports for UnavailablePrefix customers.
var errProviderUnavailable = errors.New("payment provider unavailable")

// Fake is a payment provider that moves no money. Charges succeed, except for customers whose ID starts with
// DeclinedPrefix, which are always declined, or UnavailablePrefix, which fail transiently at first. A declined bill
// stays declined, as with a real provider keyed on the bill ID. It counts failures in memory, so a restarted worker
// fails a flaky customer's charges again.
type Fake struct {
	mu sync.Mutex
	// failed counts the transient failures reported for each bill ID.
	failed map[string]int
}

// NewFake returns a Fake.
func NewFake() *Fake {
	return &Fake{failed: make(map[string]int)}
}

// Charge charges the bill's total, or fails according to the customer ID.
func (f *Fake) Charge(_ context.Context, bill *feesv1.Bill) error {
	switch customerID := bill.GetCustomerId(); {
	case strings.HasPrefix(customerID, DeclinedPrefix):
		return workflow.ErrPaymentDeclined
	case strings.HasPrefix(customerID, UnavailablePrefix):
		return f.failTransiently(bill.GetId())
	default:
		return nil
	}
}

// failTransiently fails the bill's first FlakyFailures charges, then lets them succeed.
func (f *Fake) failTransiently(billID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.failed[billID] >= FlakyFailures {
		return nil
	}

	f.failed[billID]++

	return errProviderUnavailable
}
