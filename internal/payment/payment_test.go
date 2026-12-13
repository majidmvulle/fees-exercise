package payment_test

import (
	"testing"

	"github.com/majidmvulle/fees-exercise/internal/config"
	"github.com/majidmvulle/fees-exercise/internal/payment"
)

func TestNew(t *testing.T) {
	t.Parallel()

	if provider, err := payment.New(config.Payments{Provider: payment.ProviderFake}); err != nil || provider == nil {
		t.Errorf("New(fake) = %v, %v; want the fake", provider, err)
	}

	if provider, err := payment.New(config.Payments{Provider: "other"}); err == nil {
		t.Errorf("New(other) = %v; want an error", provider)
	}
}
