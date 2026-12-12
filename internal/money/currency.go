// Package money does exact arithmetic on google.type.Money for the currencies the service bills in. Amounts are
// computed in whole minor units of their currency (cents, tetri, baisa), never in floating point.
package money

import (
	"errors"
	"fmt"
	"maps"
	"slices"
)

// Supported currencies. Adding one is one entry in minorUnitExponents.
const (
	CurrencyGEL Currency = "GEL"
	CurrencyUSD Currency = "USD"
	CurrencyOMR Currency = "OMR"
)

// ErrUnsupportedCurrency is returned for a currency code the service does not bill in.
var ErrUnsupportedCurrency = errors.New("unsupported currency")

// minorUnitExponents is how many decimal digits each currency's minor unit has: 2 for tetri and cents, 3 for baisa.
//
//nolint:mnd // The exponents are ISO 4217 data, and this table is the one place they are written down.
var minorUnitExponents = map[Currency]int{
	CurrencyGEL: 2,
	CurrencyUSD: 2,
	CurrencyOMR: 3,
}

// Currency is an ISO 4217 code the service bills in.
type Currency string

// CurrencyFromCode returns the supported currency with the given ISO 4217 code.
func CurrencyFromCode(code string) (Currency, error) {
	currency := Currency(code)
	if _, ok := minorUnitExponents[currency]; !ok {
		return "", fmt.Errorf("%w: %q, want one of %v", ErrUnsupportedCurrency, code, SupportedCurrencies())
	}

	return currency, nil
}

// SupportedCurrencies returns every currency the service bills in, sorted by code.
func SupportedCurrencies() []Currency {
	return slices.Sorted(maps.Keys(minorUnitExponents))
}

// MinorUnitExponent returns how many decimal digits the currency's minor unit has.
func (c Currency) MinorUnitExponent() int {
	return minorUnitExponents[c]
}

// String returns the ISO 4217 code.
func (c Currency) String() string {
	return string(c)
}
