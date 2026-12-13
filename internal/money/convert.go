package money

import (
	"errors"
	"fmt"
	"math/big"
	"regexp"

	moneypb "google.golang.org/genproto/googleapis/type/money"
)

// ErrInvalidRate is returned for an exchange rate that is not a positive decimal number.
var ErrInvalidRate = errors.New("exchange rate must be a positive decimal number")

// decimalPattern is a plain decimal: digits, optionally a point and more digits. No sign, exponent or spaces.
var decimalPattern = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)

// ParseRate reads an exchange rate written as a decimal, such as "2.594149", exactly: no binary floating point is
// involved, so the rate used is the rate written.
func ParseRate(text string) (*big.Rat, error) {
	if !decimalPattern.MatchString(text) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidRate, text)
	}

	rate, ok := new(big.Rat).SetString(text)
	if !ok || rate.Sign() <= 0 {
		return nil, fmt.Errorf("%w: %q", ErrInvalidRate, text)
	}

	return rate, nil
}

// Convert returns amount converted into currencyCode at rate, the number of units of currencyCode one unit of
// amount's currency is worth. The exact product is rounded half to even to currencyCode's minor unit, once, so
// conversions carry no systematic bias up or down. An amount already in currencyCode is returned unchanged whatever
// the rate.
func Convert(amount *moneypb.Money, rate *big.Rat, currencyCode string) (*moneypb.Money, error) {
	to, err := CurrencyFromCode(currencyCode)
	if err != nil {
		return nil, err
	}

	fromMinorUnits, err := MinorUnits(amount)
	if err != nil {
		return nil, err
	}

	if amount.GetCurrencyCode() == to.String() {
		return FromMinorUnits(fromMinorUnits, to.String())
	}

	if rate == nil || rate.Sign() <= 0 {
		return nil, ErrInvalidRate
	}

	from := Currency(amount.GetCurrencyCode())

	// The amount in to's minor units is the amount in from's, divided by 10^(from's exponent) to give whole units,
	// times the rate, times 10^(to's exponent).
	product := new(big.Rat).SetInt64(fromMinorUnits)
	product.Mul(product, rate)
	product.Mul(product, new(big.Rat).SetInt64(powerOfTen(to.MinorUnitExponent())))
	product.Quo(product, new(big.Rat).SetInt64(powerOfTen(from.MinorUnitExponent())))

	toMinorUnits := roundHalfToEven(product)
	if !toMinorUnits.IsInt64() {
		return nil, ErrAmountOverflow
	}

	return FromMinorUnits(toMinorUnits.Int64(), to.String())
}

// roundHalfToEven rounds value to the nearest integer, and a tie to the even neighbour.
func roundHalfToEven(value *big.Rat) *big.Int {
	quotient, remainder := new(big.Int).QuoRem(value.Num(), value.Denom(), new(big.Int))

	// Compare twice the remainder's size with the denominator: below rounds towards zero, above away from it, and
	// equal is a tie.
	twiceRemainder := new(big.Int).Abs(remainder)
	twiceRemainder.Lsh(twiceRemainder, 1)

	comparison := twiceRemainder.Cmp(value.Denom())
	if comparison > 0 || (comparison == 0 && quotient.Bit(0) == 1) {
		if value.Sign() < 0 {
			return quotient.Sub(quotient, big.NewInt(1))
		}

		return quotient.Add(quotient, big.NewInt(1))
	}

	return quotient
}
