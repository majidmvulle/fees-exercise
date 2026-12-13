// Package payment charges closed bills. Which provider charges them is configuration: New builds the one
// fees.config.toml names, so swapping providers changes no caller. The only provider so far is a fake whose outcome
// depends on the customer ID, so a demo can show every charge outcome on demand.
package payment

import (
	"context"
	"errors"
	"fmt"

	feesv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/v1"
	"github.com/majidmvulle/fees-exercise/internal/config"
)

// ProviderFake names the fake provider.
const ProviderFake = "fake"

// errUnknownProvider is returned by New for a provider name it does not know.
var errUnknownProvider = errors.New("unknown payment provider")

// Provider charges bills. Every provider New can build satisfies it.
type Provider interface {
	// Charge charges the bill's total. It fails with workflow.ErrPaymentDeclined when retrying cannot help, and with
	// any other error when it may. Charging the same bill again must not charge it twice.
	Charge(ctx context.Context, bill *feesv1.Bill) error
}

// New returns the provider settings name.
func New(settings config.Payments) (Provider, error) {
	switch settings.Provider {
	case ProviderFake:
		return NewFake(), nil
	default:
		return nil, fmt.Errorf("%w: %q", errUnknownProvider, settings.Provider)
	}
}
