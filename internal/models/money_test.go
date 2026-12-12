package models_test

import (
	"errors"
	"math"
	"testing"

	"github.com/majidmvulle/fees-exercise/internal/models"
)

const (
	gel = "GEL"
	usd = "USD"
	omr = "OMR"
)

func TestCurrencyFromCode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		code         string
		wantExponent int
	}{
		{code: gel, wantExponent: 2},
		{code: usd, wantExponent: 2},
		{code: omr, wantExponent: 3},
	}

	for _, tt := range tests {
		t.Run(tt.code, func(t *testing.T) {
			t.Parallel()

			currency, err := models.CurrencyFromCode(tt.code)
			if err != nil {
				t.Fatalf("CurrencyFromCode(%q): %v", tt.code, err)
			}

			if currency.String() != tt.code || currency.MinorUnitExponent() != tt.wantExponent {
				t.Errorf("CurrencyFromCode(%q) = %s with exponent %d, want exponent %d",
					tt.code, currency, currency.MinorUnitExponent(), tt.wantExponent)
			}
		})
	}
}

func TestCurrencyFromCode_RejectsUnsupportedCodes(t *testing.T) {
	t.Parallel()

	for _, code := range []string{"EUR", "usd", ""} {
		if _, err := models.CurrencyFromCode(code); !errors.Is(err, models.ErrUnsupportedCurrency) {
			t.Errorf("CurrencyFromCode(%q) error = %v, want %v", code, err, models.ErrUnsupportedCurrency)
		}
	}
}

func TestNewMoney(t *testing.T) {
	t.Parallel()

	money, err := models.NewMoney(1234, models.CurrencyOMR)
	if err != nil {
		t.Fatalf("NewMoney: %v", err)
	}

	assertMoney(t, money, 1234, models.CurrencyOMR)

	if _, err := models.NewMoney(100, models.Currency("EUR")); !errors.Is(err, models.ErrUnsupportedCurrency) {
		t.Errorf("NewMoney(EUR) error = %v, want %v", err, models.ErrUnsupportedCurrency)
	}
}

func TestMoneyFromUnitsAndNanos(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		currencyCode   string
		units          int64
		nanos          int32
		wantMinorUnits int64
	}{
		{name: "USD whole and cents", currencyCode: usd, units: 12, nanos: 340_000_000, wantMinorUnits: 1234},
		{name: "USD cents only", currencyCode: usd, nanos: 10_000_000, wantMinorUnits: 1},
		{name: "GEL whole units", currencyCode: gel, units: 5, wantMinorUnits: 500},
		{name: "OMR three decimals", currencyCode: omr, units: 1, nanos: 234_000_000, wantMinorUnits: 1234},
		{name: "OMR one baisa", currencyCode: omr, nanos: 1_000_000, wantMinorUnits: 1},
		{name: "zero", currencyCode: usd, wantMinorUnits: 0},
		{name: "negative", currencyCode: usd, units: -1, nanos: -500_000_000, wantMinorUnits: -150},
		{name: "negative nanos only", currencyCode: omr, nanos: -5_000_000, wantMinorUnits: -5},
		{
			name: "largest units that fit", currencyCode: usd, units: math.MaxInt64 / 100,
			wantMinorUnits: math.MaxInt64 / 100 * 100,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			money, err := models.MoneyFromUnitsAndNanos(tt.currencyCode, tt.units, tt.nanos)
			if err != nil {
				t.Fatalf("MoneyFromUnitsAndNanos(%s, %d, %d): %v", tt.currencyCode, tt.units, tt.nanos, err)
			}

			assertMoney(t, money, tt.wantMinorUnits, models.Currency(tt.currencyCode))
		})
	}
}

func TestMoneyFromUnitsAndNanos_RejectsInvalidAmounts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		currencyCode string
		units        int64
		nanos        int32
		wantErr      error
	}{
		{name: "USD half a cent", currencyCode: usd, nanos: 5_000_000, wantErr: models.ErrSubMinorPrecision},
		{name: "OMR fourth decimal", currencyCode: omr, units: 1, nanos: 234_500_000, wantErr: models.ErrSubMinorPrecision},
		{name: "one nano", currencyCode: gel, nanos: 1, wantErr: models.ErrSubMinorPrecision},
		{name: "positive units, negative nanos", currencyCode: usd, units: 1, nanos: -1, wantErr: models.ErrMixedSigns},
		{name: "negative units, positive nanos", currencyCode: usd, units: -1, nanos: 1, wantErr: models.ErrMixedSigns},
		{name: "nanos too large", currencyCode: usd, nanos: 1_000_000_000, wantErr: models.ErrNanosOutOfRange},
		{name: "nanos too small", currencyCode: usd, nanos: -1_000_000_000, wantErr: models.ErrNanosOutOfRange},
		{name: "units overflow", currencyCode: usd, units: math.MaxInt64 / 10, wantErr: models.ErrAmountOverflow},
		{name: "negative units overflow", currencyCode: omr, units: math.MinInt64 / 10, wantErr: models.ErrAmountOverflow},
		{
			name: "nanos push past the limit", currencyCode: usd, units: math.MaxInt64 / 100, nanos: 990_000_000,
			wantErr: models.ErrAmountOverflow,
		},
		{name: "unsupported currency", currencyCode: "EUR", units: 1, wantErr: models.ErrUnsupportedCurrency},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := models.MoneyFromUnitsAndNanos(tt.currencyCode, tt.units, tt.nanos)
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("MoneyFromUnitsAndNanos(%s, %d, %d) error = %v, want %v",
					tt.currencyCode, tt.units, tt.nanos, err, tt.wantErr)
			}
		})
	}
}

func TestMoney_UnitsAndNanos(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		money     models.Money
		wantUnits int64
		wantNanos int32
	}{
		{name: "USD", money: mustMoney(t, 1234, models.CurrencyUSD), wantUnits: 12, wantNanos: 340_000_000},
		{name: "OMR", money: mustMoney(t, 1234, models.CurrencyOMR), wantUnits: 1, wantNanos: 234_000_000},
		{name: "fraction only", money: mustMoney(t, 5, models.CurrencyGEL), wantUnits: 0, wantNanos: 50_000_000},
		{name: "negative", money: mustMoney(t, -150, models.CurrencyUSD), wantUnits: -1, wantNanos: -500_000_000},
		{
			name: "largest", money: mustMoney(t, math.MaxInt64, models.CurrencyOMR),
			wantUnits: math.MaxInt64 / 1000, wantNanos: 807_000_000,
		},
		{
			name: "smallest", money: mustMoney(t, math.MinInt64, models.CurrencyUSD),
			wantUnits: math.MinInt64 / 100, wantNanos: -80_000_000,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			units, nanos := tt.money.UnitsAndNanos()
			if units != tt.wantUnits || nanos != tt.wantNanos {
				t.Errorf("UnitsAndNanos() = (%d, %d), want (%d, %d)", units, nanos, tt.wantUnits, tt.wantNanos)
			}

			roundTripped, err := models.MoneyFromUnitsAndNanos(tt.money.Currency().String(), units, nanos)
			if err != nil {
				t.Fatalf("MoneyFromUnitsAndNanos round trip: %v", err)
			}

			assertMoney(t, roundTripped, tt.money.MinorUnits(), tt.money.Currency())
		})
	}
}

func TestMoney_Add(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		a, b models.Money
		want int64
	}{
		{
			name: "sums minor units", a: mustMoney(t, 150, models.CurrencyUSD),
			b: mustMoney(t, 275, models.CurrencyUSD), want: 425,
		},
		{
			name: "reaches the maximum", a: mustMoney(t, math.MaxInt64-1, models.CurrencyOMR),
			b: mustMoney(t, 1, models.CurrencyOMR), want: math.MaxInt64,
		},
		{
			name: "negative operand", a: mustMoney(t, 100, models.CurrencyGEL),
			b: mustMoney(t, -40, models.CurrencyGEL), want: 60,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			sum, err := tt.a.Add(tt.b)
			if err != nil {
				t.Fatalf("Add: %v", err)
			}

			assertMoney(t, sum, tt.want, tt.a.Currency())
		})
	}
}

func TestMoney_Add_RejectsOverflowAndMixedCurrencies(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		a, b    models.Money
		wantErr error
	}{
		{
			name: "overflow", a: mustMoney(t, math.MaxInt64, models.CurrencyUSD), b: mustMoney(t, 1, models.CurrencyUSD),
			wantErr: models.ErrAmountOverflow,
		},
		{
			name: "underflow", a: mustMoney(t, math.MinInt64, models.CurrencyUSD), b: mustMoney(t, -1, models.CurrencyUSD),
			wantErr: models.ErrAmountOverflow,
		},
		{
			name: "currency mismatch", a: mustMoney(t, 100, models.CurrencyUSD), b: mustMoney(t, 100, models.CurrencyGEL),
			wantErr: models.ErrCurrencyMismatch,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if _, err := tt.a.Add(tt.b); !errors.Is(err, tt.wantErr) {
				t.Errorf("Add error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestMoney_IsPositive(t *testing.T) {
	t.Parallel()

	tests := []struct {
		minorUnits int64
		want       bool
	}{
		{minorUnits: 1, want: true},
		{minorUnits: 0, want: false},
		{minorUnits: -1, want: false},
	}

	for _, tt := range tests {
		if got := mustMoney(t, tt.minorUnits, models.CurrencyUSD).IsPositive(); got != tt.want {
			t.Errorf("IsPositive() for %d = %t, want %t", tt.minorUnits, got, tt.want)
		}
	}
}

func TestMoney_String(t *testing.T) {
	t.Parallel()

	tests := []struct {
		money models.Money
		want  string
	}{
		{money: mustMoney(t, 1234, models.CurrencyOMR), want: "OMR 1.234"},
		{money: mustMoney(t, 1205, models.CurrencyUSD), want: "USD 12.05"},
		{money: mustMoney(t, 7, models.CurrencyGEL), want: "GEL 0.07"},
		{money: mustMoney(t, -150, models.CurrencyUSD), want: "USD -1.50"},
		{money: mustMoney(t, -5, models.CurrencyOMR), want: "OMR -0.005"},
		{money: mustMoney(t, 0, models.CurrencyUSD), want: "USD 0.00"},
	}

	for _, tt := range tests {
		if got := tt.money.String(); got != tt.want {
			t.Errorf("String() = %q, want %q", got, tt.want)
		}
	}
}

func mustMoney(t *testing.T, minorUnits int64, currency models.Currency) models.Money {
	t.Helper()

	money, err := models.NewMoney(minorUnits, currency)
	if err != nil {
		t.Fatalf("NewMoney(%d, %s): %v", minorUnits, currency, err)
	}

	return money
}

func assertMoney(t *testing.T, money models.Money, wantMinorUnits int64, wantCurrency models.Currency) {
	t.Helper()

	if money.MinorUnits() != wantMinorUnits || money.Currency() != wantCurrency {
		t.Errorf("money = %d %s, want %d %s", money.MinorUnits(), money.Currency(), wantMinorUnits, wantCurrency)
	}
}
