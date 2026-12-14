package exchange

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/majidmvulle/fees-exercise/internal/client/openerapi"
	"github.com/majidmvulle/fees-exercise/internal/money"
)

//go:generate go tool mockgen -source=openerapi.go -destination=mocks_openerapi_test.go -package=exchange_test -mock_names=latestRates=MockLatestRates

// fallbackLifetime is how long rates are kept when the endpoint does not say when it next updates them.
const fallbackLifetime = time.Hour

// latestRates fetches a base currency's latest rates. *openerapi.Client is one.
type latestRates interface {
	Latest(ctx context.Context, base string) (*openerapi.Latest, error)
}

// OpenERAPI is the Provider backed by ExchangeRate-API's open endpoint. It keeps each base currency's rates until the
// endpoint's next update, since the endpoint asks callers not to fetch more often than that.
type OpenERAPI struct {
	client latestRates
	now    func() time.Time

	mu    sync.Mutex
	cache map[string]snapshot // Base currency to its latest rates.
}

// snapshot is one fetch of a base currency's rates, and when to fetch them again.
type snapshot struct {
	latest    *openerapi.Latest
	expiresAt time.Time
}

// NewOpenERAPI returns the provider over client, telling the time with now.
func NewOpenERAPI(client latestRates, now func() time.Time) *OpenERAPI {
	return &OpenERAPI{client: client, now: now, cache: make(map[string]snapshot)}
}

// Rate returns how many units of currency to one unit of currency from is worth.
func (p *OpenERAPI) Rate(ctx context.Context, from, to string) (Rate, error) {
	latest, err := p.latest(ctx, from)
	if err != nil {
		return Rate{}, err
	}

	value, ok := latest.Rates[to]
	if !ok {
		if _, err := money.CurrencyFromCode(to); err != nil {
			return Rate{}, fmt.Errorf("%w: %s to %s", ErrUnsupportedPair, from, to)
		}

		return Rate{}, fmt.Errorf("%w: the %s rates have no %s rate", ErrUnavailable, from, to)
	}

	return Rate{Value: value, PublishedAt: latest.LastUpdate}, nil
}

// latest returns the rates of currency from, fetching them unless a fetch is still current.
func (p *OpenERAPI) latest(ctx context.Context, from string) (*openerapi.Latest, error) {
	p.mu.Lock()
	cached, ok := p.cache[from]
	p.mu.Unlock()

	if ok && p.now().Before(cached.expiresAt) {
		return cached.latest, nil
	}

	latest, err := p.client.Latest(ctx, from)

	switch {
	case errors.Is(err, openerapi.ErrUnsupportedCode):
		return nil, fmt.Errorf("%w: %w", ErrUnsupportedPair, err)
	case err != nil:
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}

	expiresAt := latest.NextUpdate
	if !expiresAt.After(p.now()) {
		expiresAt = p.now().Add(fallbackLifetime)
	}

	if quotesEverySupported(latest) { // An answer missing one is degraded: fetch again next time.
		p.mu.Lock()
		p.cache[from] = snapshot{latest: latest, expiresAt: expiresAt}
		p.mu.Unlock()
	}

	return latest, nil
}

// quotesEverySupported reports whether latest has a rate for every currency the service bills in.
func quotesEverySupported(latest *openerapi.Latest) bool {
	for _, currency := range money.SupportedCurrencies() {
		if _, ok := latest.Rates[currency.String()]; !ok {
			return false
		}
	}

	return true
}
