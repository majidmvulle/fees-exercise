// Package openerapi is a client of ExchangeRate-API's free open endpoint (https://www.exchangerate-api.com/docs/free),
// which needs no key and publishes new rates once a day. It speaks the endpoint's API and nothing else: caching and
// what a failure means to a bill belong to the exchange-rate provider built on it.
package openerapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"time"
)

// DefaultBaseURL is the open endpoint's address. Rates by ExchangeRate-API (https://www.exchangerate-api.com).
const DefaultBaseURL = "https://open.er-api.com/v6"

// rateDigits is how many decimal places a rate the endpoint wrote in exponent form is written back with.
const rateDigits = 12

var (
	// ErrUnsupportedCode is returned when the endpoint does not quote the base currency.
	ErrUnsupportedCode = errors.New("the endpoint does not quote this currency")
	// ErrRequestFailed is returned when the endpoint cannot be reached or answers with an error.
	ErrRequestFailed = errors.New("exchange-rate request failed")
)

// Latest is one base currency's latest rates.
type Latest struct {
	// Rates maps each quoted currency to the value of one unit of the base in it, as a positive decimal such as
	// "2.594149". Rates keep the endpoint's text, so none passes through binary floating point.
	Rates map[string]string
	// LastUpdate is when the endpoint published these rates.
	LastUpdate time.Time
	// NextUpdate is when the endpoint will publish new rates, or zero if it did not say. It asks callers not to fetch
	// again before then.
	NextUpdate time.Time
}

// Client calls the open endpoint.
type Client struct {
	baseURL string
	http    *http.Client
}

// latestResponse is the part of the endpoint's answer the client reads.
type latestResponse struct {
	Result             string                 `json:"result"`
	ErrorType          string                 `json:"error-type"`
	BaseCode           string                 `json:"base_code"`
	TimeLastUpdateUnix int64                  `json:"time_last_update_unix"`
	TimeNextUpdateUnix int64                  `json:"time_next_update_unix"`
	Rates              map[string]json.Number `json:"rates"`
}

// NewClient returns a client of the endpoint at baseURL, normally DefaultBaseURL.
func NewClient(baseURL string, httpClient *http.Client) *Client {
	return &Client{baseURL: strings.TrimSuffix(baseURL, "/"), http: httpClient}
}

// Latest returns the latest rates of currency base.
func (c *Client) Latest(ctx context.Context, base string) (*Latest, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/latest/"+base, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("building the rates request: %w", err)
	}

	response, err := c.http.Do(request)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrRequestFailed, err)
	}

	defer func() { _ = response.Body.Close() }() // Only read from; a failed close loses nothing.

	answer, err := decode(response, base)
	if err != nil {
		return nil, err
	}

	latest := &Latest{
		Rates:      make(map[string]string, len(answer.Rates)),
		LastUpdate: time.Unix(answer.TimeLastUpdateUnix, 0).UTC(),
	}

	if answer.TimeNextUpdateUnix != 0 {
		latest.NextUpdate = time.Unix(answer.TimeNextUpdateUnix, 0).UTC()
	}

	for code, number := range answer.Rates {
		if value, ok := decimal(number); ok {
			latest.Rates[code] = value
		}
	}

	return latest, nil
}

// decode reads the endpoint's answer, telling a currency it does not quote from any other failure.
func decode(response *http.Response, base string) (*latestResponse, error) {
	var answer latestResponse

	if err := json.NewDecoder(response.Body).Decode(&answer); err != nil {
		return nil, fmt.Errorf("%w: status %d: decoding the answer: %w", ErrRequestFailed, response.StatusCode, err)
	}

	if answer.Result == "error" && answer.ErrorType == "unsupported-code" {
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedCode, base)
	}

	if response.StatusCode != http.StatusOK || answer.Result != "success" {
		return nil, fmt.Errorf("%w: status %d, result %q, error type %q", ErrRequestFailed, response.StatusCode,
			answer.Result, answer.ErrorType)
	}

	if answer.BaseCode != base {
		return nil, fmt.Errorf("%w: asked for %s rates, got %q", ErrRequestFailed, base, answer.BaseCode)
	}

	return &answer, nil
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
