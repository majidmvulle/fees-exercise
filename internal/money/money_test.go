package money_test

import (
	"errors"
	"math"
	"testing"

	moneypb "google.golang.org/genproto/googleapis/type/money"
	"google.golang.org/protobuf/proto"

	"github.com/majidmvulle/fees-exercise/internal/money"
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

			currency, err := money.CurrencyFromCode(tt.code)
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
		if _, err := money.CurrencyFromCode(code); !errors.Is(err, money.ErrUnsupportedCurrency) {
			t.Errorf("CurrencyFromCode(%q) error = %v, want %v", code, err, money.ErrUnsupportedCurrency)
		}
	}
}

func TestMinorUnits(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		amount *moneypb.Money
		want   int64
	}{
		{name: "USD whole and cents", amount: amount(usd, 12, 340_000_000), want: 1234},
		{name: "USD cents only", amount: amount(usd, 0, 10_000_000), want: 1},
		{name: "GEL whole units", amount: amount(gel, 5, 0), want: 500},
		{name: "OMR three decimals", amount: amount(omr, 1, 234_000_000), want: 1234},
		{name: "OMR one baisa", amount: amount(omr, 0, 1_000_000), want: 1},
		{name: "zero", amount: amount(usd, 0, 0), want: 0},
		{name: "negative", amount: amount(usd, -1, -500_000_000), want: -150},
		{name: "negative nanos only", amount: amount(omr, 0, -5_000_000), want: -5},
		{name: "largest units that fit", amount: amount(usd, math.MaxInt64/100, 0), want: math.MaxInt64 / 100 * 100},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := money.MinorUnits(tt.amount)
			if err != nil {
				t.Fatalf("MinorUnits(%v): %v", tt.amount, err)
			}

			if got != tt.want {
				t.Errorf("MinorUnits(%v) = %d, want %d", tt.amount, got, tt.want)
			}
		})
	}
}

func TestMinorUnits_RejectsAmountsItCannotHoldExactly(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		amount  *moneypb.Money
		wantErr error
	}{
		{name: "USD half a cent", amount: amount(usd, 0, 5_000_000), wantErr: money.ErrSubMinorPrecision},
		{name: "OMR fourth decimal", amount: amount(omr, 1, 234_500_000), wantErr: money.ErrSubMinorPrecision},
		{name: "one nano", amount: amount(gel, 0, 1), wantErr: money.ErrSubMinorPrecision},
		{name: "positive units, negative nanos", amount: amount(usd, 1, -1), wantErr: money.ErrMixedSigns},
		{name: "negative units, positive nanos", amount: amount(usd, -1, 1), wantErr: money.ErrMixedSigns},
		{name: "nanos too large", amount: amount(usd, 0, 1_000_000_000), wantErr: money.ErrNanosOutOfRange},
		{name: "nanos too small", amount: amount(usd, 0, -1_000_000_000), wantErr: money.ErrNanosOutOfRange},
		{name: "units overflow", amount: amount(usd, math.MaxInt64/10, 0), wantErr: money.ErrAmountOverflow},
		{name: "negative units overflow", amount: amount(omr, math.MinInt64/10, 0), wantErr: money.ErrAmountOverflow},
		{
			name: "nanos push past the limit", amount: amount(usd, math.MaxInt64/100, 990_000_000),
			wantErr: money.ErrAmountOverflow,
		},
		{name: "unsupported currency", amount: amount("EUR", 1, 0), wantErr: money.ErrUnsupportedCurrency},
		{name: "missing", amount: nil, wantErr: money.ErrUnsupportedCurrency},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if _, err := money.MinorUnits(tt.amount); !errors.Is(err, tt.wantErr) {
				t.Errorf("MinorUnits(%v) error = %v, want %v", tt.amount, err, tt.wantErr)
			}
		})
	}
}

func TestFromMinorUnits(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		minorUnits int64
		currency   string
		want       *moneypb.Money
	}{
		{name: "USD", minorUnits: 1234, currency: usd, want: amount(usd, 12, 340_000_000)},
		{name: "OMR", minorUnits: 1234, currency: omr, want: amount(omr, 1, 234_000_000)},
		{name: "fraction only", minorUnits: 5, currency: gel, want: amount(gel, 0, 50_000_000)},
		{name: "negative", minorUnits: -150, currency: usd, want: amount(usd, -1, -500_000_000)},
		{name: "largest", minorUnits: math.MaxInt64, currency: omr, want: amount(omr, math.MaxInt64/1000, 807_000_000)},
		{name: "smallest", minorUnits: math.MinInt64, currency: usd, want: amount(usd, math.MinInt64/100, -80_000_000)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := money.FromMinorUnits(tt.minorUnits, tt.currency)
			if err != nil {
				t.Fatalf("FromMinorUnits: %v", err)
			}

			if !proto.Equal(got, tt.want) {
				t.Errorf("FromMinorUnits(%d, %s) = %v, want %v", tt.minorUnits, tt.currency, got, tt.want)
			}

			assertMinorUnits(t, got, tt.minorUnits)
		})
	}
}

func TestFromMinorUnits_RejectsUnsupportedCurrencies(t *testing.T) {
	t.Parallel()

	if _, err := money.FromMinorUnits(100, "EUR"); !errors.Is(err, money.ErrUnsupportedCurrency) {
		t.Errorf("FromMinorUnits(EUR) error = %v, want %v", err, money.ErrUnsupportedCurrency)
	}
}

func TestAdd(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		a, b *moneypb.Money
		want *moneypb.Money
	}{
		{name: "carries cents into units", a: amount(usd, 1, 500_000_000), b: amount(usd, 2, 750_000_000),
			want: amount(usd, 4, 250_000_000)},
		{name: "OMR", a: amount(omr, 0, 999_000_000), b: amount(omr, 0, 1_000_000), want: amount(omr, 1, 0)},
		{name: "negative operand", a: amount(gel, 1, 0), b: amount(gel, 0, -400_000_000),
			want: amount(gel, 0, 600_000_000)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := money.Add(tt.a, tt.b)
			if err != nil {
				t.Fatalf("Add: %v", err)
			}

			if !proto.Equal(got, tt.want) {
				t.Errorf("Add(%v, %v) = %v, want %v", tt.a, tt.b, got, tt.want)
			}
		})
	}
}

func TestAdd_RejectsOverflowMixedCurrenciesAndInvalidAmounts(t *testing.T) {
	t.Parallel()

	largest, err := money.FromMinorUnits(math.MaxInt64, usd)
	if err != nil {
		t.Fatalf("FromMinorUnits: %v", err)
	}

	smallest, err := money.FromMinorUnits(math.MinInt64, usd)
	if err != nil {
		t.Fatalf("FromMinorUnits: %v", err)
	}

	tests := []struct {
		name    string
		a, b    *moneypb.Money
		wantErr error
	}{
		{name: "overflow", a: largest, b: amount(usd, 0, 10_000_000), wantErr: money.ErrAmountOverflow},
		{name: "underflow", a: smallest, b: amount(usd, 0, -10_000_000), wantErr: money.ErrAmountOverflow},
		{name: "currency mismatch", a: amount(usd, 1, 0), b: amount(gel, 1, 0), wantErr: money.ErrCurrencyMismatch},
		{name: "invalid first", a: amount(usd, 0, 1), b: amount(usd, 1, 0), wantErr: money.ErrSubMinorPrecision},
		{name: "invalid second", a: amount(usd, 1, 0), b: amount(usd, 0, 1), wantErr: money.ErrSubMinorPrecision},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if _, err := money.Add(tt.a, tt.b); !errors.Is(err, tt.wantErr) {
				t.Errorf("Add error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

// assertMinorUnits checks that amount converts back to wantMinorUnits.
func assertMinorUnits(t *testing.T, amount *moneypb.Money, wantMinorUnits int64) {
	t.Helper()

	got, err := money.MinorUnits(amount)
	if err != nil || got != wantMinorUnits {
		t.Errorf("MinorUnits(%v) = %d, %v; want %d", amount, got, err, wantMinorUnits)
	}
}

func amount(currencyCode string, units int64, nanos int32) *moneypb.Money {
	return &moneypb.Money{CurrencyCode: currencyCode, Units: units, Nanos: nanos}
}
