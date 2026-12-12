package money

import (
	"errors"
	"fmt"
	"math"

	moneypb "google.golang.org/genproto/googleapis/type/money"
)

// nanosPerUnit is the scale of google.type.Money's nanos: one whole unit is 10^9 nanos.
const nanosPerUnit = 1_000_000_000

// Errors returned for amounts the service cannot hold exactly.
var (
	ErrNanosOutOfRange   = errors.New("nanos must be between -999999999 and 999999999")
	ErrMixedSigns        = errors.New("units and nanos must not have opposite signs")
	ErrSubMinorPrecision = errors.New("amount is not a whole number of minor units")
	ErrAmountOverflow    = errors.New("amount is too large")
	ErrCurrencyMismatch  = errors.New("currencies differ")
)

// MinorUnits returns amount as a count of its currency's minor units, for example 1234 for OMR 1.234. It rejects an
// amount with more precision than the currency's minor unit rather than rounding it: rounding is the caller's
// decision. It also enforces google.type.Money's own rules: nanos below one unit, and no opposite signs.
func MinorUnits(amount *moneypb.Money) (int64, error) {
	currency, err := CurrencyFromCode(amount.GetCurrencyCode())
	if err != nil {
		return 0, err
	}

	units, nanos := amount.GetUnits(), amount.GetNanos()

	if err := checkDecimalParts(units, nanos); err != nil {
		return 0, err
	}

	nanosPerMinorUnit := int32(nanosPerUnit / powerOfTen(currency.MinorUnitExponent()))
	if nanos%nanosPerMinorUnit != 0 {
		return 0, fmt.Errorf("%w: %s allows %d decimal places", ErrSubMinorPrecision, currency,
			currency.MinorUnitExponent())
	}

	wholeMinorUnits, err := multiplyChecked(units, powerOfTen(currency.MinorUnitExponent()))
	if err != nil {
		return 0, err
	}

	return addChecked(wholeMinorUnits, int64(nanos/nanosPerMinorUnit))
}

// FromMinorUnits returns minorUnits of the currency's minor unit as a google.type.Money, for example OMR 1.234 for
// 1234 baisa.
func FromMinorUnits(minorUnits int64, currencyCode string) (*moneypb.Money, error) {
	currency, err := CurrencyFromCode(currencyCode)
	if err != nil {
		return nil, err
	}

	minorUnitsPerUnit := powerOfTen(currency.MinorUnitExponent())
	nanosPerMinorUnit := nanosPerUnit / minorUnitsPerUnit

	return &moneypb.Money{
		CurrencyCode: currency.String(),
		Units:        minorUnits / minorUnitsPerUnit,
		Nanos:        int32((minorUnits % minorUnitsPerUnit) * nanosPerMinorUnit),
	}, nil
}

// Add returns a + b. It fails rather than wrapping around when the sum does not fit, and when the currencies
// differ: there is no currency conversion.
func Add(a, b *moneypb.Money) (*moneypb.Money, error) {
	if a.GetCurrencyCode() != b.GetCurrencyCode() {
		return nil, fmt.Errorf("%w: %s and %s", ErrCurrencyMismatch, a.GetCurrencyCode(), b.GetCurrencyCode())
	}

	aMinorUnits, err := MinorUnits(a)
	if err != nil {
		return nil, err
	}

	bMinorUnits, err := MinorUnits(b)
	if err != nil {
		return nil, err
	}

	sum, err := addChecked(aMinorUnits, bMinorUnits)
	if err != nil {
		return nil, err
	}

	return FromMinorUnits(sum, a.GetCurrencyCode())
}

// checkDecimalParts enforces google.type.Money's own rules: nanos below one unit, and no opposite signs.
func checkDecimalParts(units int64, nanos int32) error {
	if nanos <= -nanosPerUnit || nanos >= nanosPerUnit {
		return fmt.Errorf("%w: got %d", ErrNanosOutOfRange, nanos)
	}

	if (units > 0 && nanos < 0) || (units < 0 && nanos > 0) {
		return fmt.Errorf("%w: units %d, nanos %d", ErrMixedSigns, units, nanos)
	}

	return nil
}

// addChecked returns a + b, or ErrAmountOverflow if the sum does not fit in an int64.
func addChecked(a, b int64) (int64, error) {
	if (b > 0 && a > math.MaxInt64-b) || (b < 0 && a < math.MinInt64-b) {
		return 0, ErrAmountOverflow
	}

	return a + b, nil
}

// multiplyChecked returns a * b for a positive b, or ErrAmountOverflow if the product does not fit in an int64.
func multiplyChecked(a, b int64) (int64, error) {
	if a > math.MaxInt64/b || a < math.MinInt64/b {
		return 0, ErrAmountOverflow
	}

	return a * b, nil
}

// powerOfTen returns 10^exponent for a small non-negative exponent.
func powerOfTen(exponent int) int64 {
	result := int64(1)
	for range exponent {
		result *= 10
	}

	return result
}
