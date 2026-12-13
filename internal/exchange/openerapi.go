// Package exchange fetches currency exchange rates from ExchangeRate-API's free open endpoint
// (https://www.exchangerate-api.com/docs/free), which needs no key and publishes new rates once a day.
package exchange

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"
)

// DefaultBaseURL is the open endpoint's address. Rates by ExchangeRate-API (https://www.exchangerate-api.com).
const DefaultBaseURL = "https://open.er-api.com/v6"

// fallbackLifetime is how long rates are kept when the provider does not say when it next updates them.
const fallbackLifetime = time.Hour

// rateDigits is how many decimal places a rate the provider wrote in exponent form is written back with.
const rateDigits = 12

var (
	// ErrUnavailable is returned when the provider cannot be reached or answers with an error. Retrying may help.
	ErrUnavailable = errors.New("exchange rates are unavailable")
	// ErrUnsupportedPair is returned when the provider has no rate between the two currencies. Retrying cannot help.
	ErrUnsupportedPair = errors.New("no exchange rate between these currencies")
)

// Rate is the value of one unit of one currency in another, as the provider published it.
type Rate struct {
	// Value is a positive decimal, such as "2.594149".
	Value string
	// PublishedAt is when the provider published the rate.
	PublishedAt time.Time
}

// OpenERAPI reads rates from the open endpoint, keeping each base currency's rates until the provider's next
// update: the endpoint asks callers not to fetch more often than that.
type OpenERAPI struct {
	baseURL string
	client  *http.Client
	now     func() time.Time

	mu    sync.Mutex
	cache map[string]snapshot // Base currency to its latest rates.
}

// snapshot is one fetch of a base currency's rates.
type snapshot struct {
	rates       map[string]string
	publishedAt time.Time
	expiresAt   time.Time
}

// latestResponse is the part of the endpoint's answer the service reads. Rates are kept as the JSON text, so no
// rate passes through binary floating point.
type latestResponse struct {
	Result             string                 `json:"result"`
	ErrorType          string                 `json:"error-type"`
	TimeLastUpdateUnix int64                  `json:"time_last_update_unix"`
	TimeNextUpdateUnix int64                  `json:"time_next_update_unix"`
	Rates              map[string]json.Number `json:"rates"`
}

// NewOpenERAPI returns a client of the endpoint at baseURL, normally DefaultBaseURL, that tells the time with now.
func NewOpenERAPI(baseURL string, client *http.Client, now func() time.Time) *OpenERAPI {
	return &OpenERAPI{
		baseURL: strings.TrimSuffix(baseURL, "/"),
		client:  client,
		now:     now,
		cache:   make(map[string]snapshot),
	}
}

// Rate returns how many units of currency to one unit of currency from is worth.
func (p *OpenERAPI) Rate(ctx context.Context, from, to string) (Rate, error) {
	rates, err := p.ratesFrom(ctx, from)
	if err != nil {
		return Rate{}, err
	}

	value, ok := rates.rates[to]
	if !ok {
		return Rate{}, fmt.Errorf("%w: %s to %s", ErrUnsupportedPair, from, to)
	}

	return Rate{Value: value, PublishedAt: rates.publishedAt}, nil
}

// ratesFrom returns the rates of currency from, fetching them unless a fetch is still current.
func (p *OpenERAPI) ratesFrom(ctx context.Context, from string) (snapshot, error) {
	p.mu.Lock()
	cached, ok := p.cache[from]
	p.mu.Unlock()

	if ok && p.now().Before(cached.expiresAt) {
		return cached, nil
	}

	fetched, err := p.fetch(ctx, from)
	if err != nil {
		return snapshot{}, err
	}

	p.mu.Lock()
	p.cache[from] = fetched
	p.mu.Unlock()

	return fetched, nil
}

// fetch asks the endpoint for the rates of currency from.
func (p *OpenERAPI) fetch(ctx context.Context, from string) (snapshot, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+"/latest/"+from, http.NoBody)
	if err != nil {
		return snapshot{}, fmt.Errorf("building the rates request: %w", err)
	}

	response, err := p.client.Do(request)
	if err != nil {
		return snapshot{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}

	defer func() { _ = response.Body.Close() }() // Only read from; a failed close loses nothing.

	latest, err := decodeLatest(response, from)
	if err != nil {
		return snapshot{}, err
	}

	rates := make(map[string]string, len(latest.Rates))
	for code, number := range latest.Rates {
		if value, ok := decimal(number); ok {
			rates[code] = value
		}
	}

	expiresAt := time.Unix(latest.TimeNextUpdateUnix, 0)
	if latest.TimeNextUpdateUnix == 0 || !expiresAt.After(p.now()) {
		expiresAt = p.now().Add(fallbackLifetime)
	}

	return snapshot{rates: rates, publishedAt: time.Unix(latest.TimeLastUpdateUnix, 0).UTC(), expiresAt: expiresAt}, nil
}

// decodeLatest reads the endpoint's answer, telling a currency it does not quote from a failure worth retrying.
func decodeLatest(response *http.Response, from string) (*latestResponse, error) {
	var latest latestResponse

	if err := json.NewDecoder(response.Body).Decode(&latest); err != nil {
		return nil, fmt.Errorf("%w: status %d: decoding the answer: %w", ErrUnavailable, response.StatusCode, err)
	}

	if latest.Result == "error" && latest.ErrorType == "unsupported-code" {
		return nil, fmt.Errorf("%w: the provider does not quote %s", ErrUnsupportedPair, from)
	}

	if response.StatusCode != http.StatusOK || latest.Result != "success" {
		return nil, fmt.Errorf("%w: status %d, result %q, error type %q", ErrUnavailable, response.StatusCode,
			latest.Result, latest.ErrorType)
	}

	return &latest, nil
}

// decimal returns a JSON number as a plain positive decimal, such as "0.00001" for 1e-05, and whether it is one.
func decimal(number json.Number) (string, bool) {
	value, ok := new(big.Rat).SetString(number.String())
	if !ok || value.Sign() <= 0 {
		return "", false
	}

	text := number.String()
	if strings.ContainsAny(text, "eE") {
		text = strings.TrimRight(strings.TrimRight(value.FloatString(rateDigits), "0"), ".")
	}

	return text, true
}
