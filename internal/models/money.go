package models

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
)

// nanosPerUnit is the scale of the nanos part of a decimal amount: one whole unit is 10^9 nanos.
const nanosPerUnit = 1_000_000_000

// Errors returned when building or adding money.
var (
	ErrNanosOutOfRange   = errors.New("nanos must be between -999999999 and 999999999")
	ErrMixedSigns        = errors.New("units and nanos must not have opposite signs")
	ErrSubMinorPrecision = errors.New("amount is not a whole number of minor units")
	ErrAmountOverflow    = errors.New("amount is too large")
	ErrCurrencyMismatch  = errors.New("currencies differ")
)

// moneyJSON is Money's JSON form, used when money crosses a process boundary such as a Temporal payload.
type moneyJSON struct {
	MinorUnits int64    `json:"minor_units"`
	Currency   Currency `json:"currency"`
}

// Money is an exact amount in one currency, held as a count of the currency's minor units (cents, tetri, baisa).
// Its zero value has no currency; build one with NewMoney or MoneyFromUnitsAndNanos.
type Money struct {
	minorUnits int64
	currency   Currency
}

// NewMoney returns minorUnits of currency's minor unit, for example 1234 baisa for OMR 1.234.
func NewMoney(minorUnits int64, currency Currency) (Money, error) {
	if _, ok := minorUnitExponents[currency]; !ok {
		return Money{}, fmt.Errorf("%w: %q", ErrUnsupportedCurrency, currency)
	}

	return Money{minorUnits: minorUnits, currency: currency}, nil
}

// MoneyFromUnitsAndNanos converts a decimal amount, written as whole units plus billionths of a unit with the same
// sign, the way google.type.Money carries it, into exact minor units. It rejects an amount with more precision than
// the currency's minor unit rather than rounding it: rounding is the caller's decision.
func MoneyFromUnitsAndNanos(currencyCode string, units int64, nanos int32) (Money, error) {
	currency, err := CurrencyFromCode(currencyCode)
	if err != nil {
		return Money{}, err
	}

	if err := checkDecimalParts(units, nanos); err != nil {
		return Money{}, err
	}

	nanosPerMinorUnit := int32(nanosPerUnit / powerOfTen(currency.MinorUnitExponent()))
	if nanos%nanosPerMinorUnit != 0 {
		return Money{}, fmt.Errorf("%w: %s allows %d decimal places", ErrSubMinorPrecision, currency,
			currency.MinorUnitExponent())
	}

	wholeMinorUnits, err := multiplyChecked(units, powerOfTen(currency.MinorUnitExponent()))
	if err != nil {
		return Money{}, err
	}

	minorUnits, err := addChecked(wholeMinorUnits, int64(nanos/nanosPerMinorUnit))
	if err != nil {
		return Money{}, err
	}

	return Money{minorUnits: minorUnits, currency: currency}, nil
}

// MinorUnits returns the amount as a count of the currency's minor units.
func (m Money) MinorUnits() int64 {
	return m.minorUnits
}

// Currency returns the amount's currency.
func (m Money) Currency() Currency {
	return m.currency
}

// UnitsAndNanos returns the amount as whole units plus billionths of a unit, both with the amount's sign, the way
// google.type.Money carries it.
func (m Money) UnitsAndNanos() (units int64, nanos int32) {
	minorUnitsPerUnit := powerOfTen(m.currency.MinorUnitExponent())
	nanosPerMinorUnit := nanosPerUnit / minorUnitsPerUnit

	return m.minorUnits / minorUnitsPerUnit, int32((m.minorUnits % minorUnitsPerUnit) * nanosPerMinorUnit)
}

// IsPositive reports whether the amount is greater than zero.
func (m Money) IsPositive() bool {
	return m.minorUnits > 0
}

// Add returns the sum of m and other. It fails rather than wrapping around when the sum does not fit, and when the
// currencies differ: there is no currency conversion.
func (m Money) Add(other Money) (Money, error) {
	if m.currency != other.currency {
		return Money{}, fmt.Errorf("%w: %s and %s", ErrCurrencyMismatch, m.currency, other.currency)
	}

	sum, err := addChecked(m.minorUnits, other.minorUnits)
	if err != nil {
		return Money{}, err
	}

	return Money{minorUnits: sum, currency: m.currency}, nil
}

// String returns the amount as a decimal with the currency's precision, for example "OMR 1.234".
func (m Money) String() string {
	units, nanos := m.UnitsAndNanos()
	exponent := m.currency.MinorUnitExponent()

	sign := ""
	if m.minorUnits < 0 {
		sign = "-"
	}

	fraction := absInt64(int64(nanos)) / (nanosPerUnit / powerOfTen(exponent))

	return fmt.Sprintf("%s %s%d.%0*d", m.currency, sign, absInt64(units), exponent, fraction)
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

// MarshalJSON encodes the amount as its minor units and currency code.
func (m Money) MarshalJSON() ([]byte, error) {
	data, err := json.Marshal(moneyJSON{MinorUnits: m.minorUnits, Currency: m.currency})
	if err != nil {
		return nil, fmt.Errorf("encoding money: %w", err)
	}

	return data, nil
}

// UnmarshalJSON decodes an amount encoded by MarshalJSON. A zero value with no currency decodes to the zero Money;
// any other unsupported currency is rejected.
func (m *Money) UnmarshalJSON(data []byte) error {
	var decoded moneyJSON
	if err := json.Unmarshal(data, &decoded); err != nil {
		return fmt.Errorf("decoding money: %w", err)
	}

	if decoded.Currency == "" && decoded.MinorUnits == 0 {
		*m = Money{}

		return nil
	}

	money, err := NewMoney(decoded.MinorUnits, decoded.Currency)
	if err != nil {
		return err
	}

	*m = money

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

// absInt64 returns the magnitude of a value that is not math.MinInt64.
func absInt64(value int64) int64 {
	if value < 0 {
		return -value
	}

	return value
}
