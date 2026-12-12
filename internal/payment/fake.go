// Package payment charges closed bills. The only provider is a fake whose outcome depends on the customer ID, so a demo
// can show every charge outcome on demand.
package payment

import (
	"context"
	"errors"
	"strings"

	feesv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/v1"
	"github.com/majidmvulle/fees-exercise/internal/workflow"
)

const (
	// DeclinedPrefix marks customers whose charges are declined: the bill's charge fails at once.
	DeclinedPrefix = "decline_"
	// UnavailablePrefix marks customers whose charges fail transiently every time, until the retry window ends.
	UnavailablePrefix = "flaky_"
)

// errProviderUnavailable is the transient failure the fake reports for UnavailablePrefix customers.
var errProviderUnavailable = errors.New("payment provider unavailable")

// Fake is a payment provider that moves no money. Charges succeed, except for customers whose ID starts with
// DeclinedPrefix or UnavailablePrefix. Charging the same bill again gives the same outcome, as a real provider keyed
// on the bill ID would.
type Fake struct{}

// NewFake returns a Fake.
func NewFake() *Fake {
	return &Fake{}
}

// Charge charges the bill's total, or fails according to the customer ID.
func (*Fake) Charge(_ context.Context, bill *feesv1.Bill) error {
	switch customerID := bill.GetCustomerId(); {
	case strings.HasPrefix(customerID, DeclinedPrefix):
		return workflow.ErrPaymentDeclined
	case strings.HasPrefix(customerID, UnavailablePrefix):
		return errProviderUnavailable
	default:
		return nil
	}
}
