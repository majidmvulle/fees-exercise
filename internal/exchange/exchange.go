// Package exchange gives the conversion rates of fees in another currency than their bill's. Which provider supplies
// them is configuration: New builds the one fees.config.toml names, and each provider adapts a vendor client from
// internal/client to the same Provider, so swapping vendors changes no caller.
package exchange

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/majidmvulle/fees-exercise/internal/client/httpclient"
	"github.com/majidmvulle/fees-exercise/internal/client/openerapi"
	"github.com/majidmvulle/fees-exercise/internal/config"
)

// ProviderOpenERAPI names the provider backed by ExchangeRate-API's free open endpoint.
const ProviderOpenERAPI = "openerapi"

var (
	// ErrUnavailable is returned when the provider cannot give a rate now. Retrying may help.
	ErrUnavailable = errors.New("exchange rates are unavailable")
	// ErrUnsupportedPair is returned when the provider has no rate between the two currencies. Retrying cannot help.
	ErrUnsupportedPair = errors.New("no exchange rate between these currencies")
	// errUnknownProvider is returned by New for a provider name it does not know.
	errUnknownProvider = errors.New("unknown exchange-rate provider")
	// errMissingSetting is returned by New when the chosen provider's settings are incomplete.
	errMissingSetting = errors.New("missing exchange-rate provider setting")
)

// Rate is the value of one unit of one currency in another, as the provider published it.
type Rate struct {
	// Value is a positive decimal, such as "2.594149".
	Value string
	// PublishedAt is when the provider published the rate.
	PublishedAt time.Time
}

// Provider gives exchange rates. Every provider New can build satisfies it.
type Provider interface {
	// Rate returns how many units of currency to one unit of currency from is worth. It fails with
	// ErrUnsupportedPair when there is no such rate and ErrUnavailable when there is none now.
	Rate(ctx context.Context, from, to string) (Rate, error)
}

// New returns the provider settings name, telling the time with now.
func New(settings config.ExchangeRates, now func() time.Time) (Provider, error) {
	switch settings.Provider {
	case ProviderOpenERAPI:
		endpoint := settings.OpenERAPI
		if endpoint.BaseURL == "" {
			return nil, fmt.Errorf("%w: %s.base_url", errMissingSetting, ProviderOpenERAPI)
		}

		client := openerapi.NewClient(endpoint.BaseURL, httpclient.New(config.DurationOf(endpoint.RequestTimeout)))

		return NewOpenERAPI(client, now), nil
	default:
		return nil, fmt.Errorf("%w: %q", errUnknownProvider, settings.Provider)
	}
}
