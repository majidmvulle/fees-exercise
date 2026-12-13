package money_test

import (
	"errors"
	"math/big"
	"testing"

	moneypb "google.golang.org/genproto/googleapis/type/money"
	"google.golang.org/protobuf/proto"

	"github.com/majidmvulle/fees-exercise/internal/money"
)

// convertCase is one conversion and its expected result.
type convertCase struct {
	name   string
	amount *moneypb.Money
	rate   string
	to     string
	want   *moneypb.Money
}

func TestParseRate(t *testing.T) {
	t.Parallel()

	rate, err := money.ParseRate("2.594149")
	if err != nil {
		t.Fatalf("ParseRate: %v", err)
	}

	if want := big.NewRat(2594149, 1000000); rate.Cmp(want) != 0 {
		t.Errorf("ParseRate(\"2.594149\") = %s, want %s exactly", rate, want)
	}
}

func TestParseRate_RejectsAnythingButAPositiveDecimal(t *testing.T) {
	t.Parallel()

	for _, text := range []string{"", "0", "0.000", "-1.5", "1e3", "1/3", " 1", "1.", ".5", "NaN"} {
		if _, err := money.ParseRate(text); !errors.Is(err, money.ErrInvalidRate) {
			t.Errorf("ParseRate(%q) error = %v, want %v", text, err, money.ErrInvalidRate)
		}
	}
}

// convertCases are the conversions TestConvert checks.
func convertCases() []convertCase {
	return []convertCase{
		{
			name:   "USD to GEL",
			amount: &moneypb.Money{CurrencyCode: usd, Units: 10},
			rate:   "2.594149",
			to:     gel,
			want:   &moneypb.Money{CurrencyCode: gel, Units: 25, Nanos: 940_000_000}, // 25.94149
		},
		{
			name:   "into a currency with three decimal places",
			amount: &moneypb.Money{CurrencyCode: usd, Units: 10},
			rate:   "0.384497",
			to:     omr,
			want:   &moneypb.Money{CurrencyCode: omr, Units: 3, Nanos: 845_000_000}, // 3.84497
		},
		{
			name:   "from a currency with three decimal places",
			amount: &moneypb.Money{CurrencyCode: omr, Units: 1, Nanos: 1_000_000}, // 1.001
			rate:   "2.6",
			to:     usd,
			want:   &moneypb.Money{CurrencyCode: usd, Units: 2, Nanos: 600_000_000}, // 2.6026
		},
		{
			name:   "a tie rounds down to the even cent",
			amount: &moneypb.Money{CurrencyCode: usd, Nanos: 10_000_000}, // 0.01
			rate:   "2.5",
			to:     gel,
			want:   &moneypb.Money{CurrencyCode: gel, Nanos: 20_000_000}, // 0.025
		},
		{
			name:   "a tie rounds up to the even cent",
			amount: &moneypb.Money{CurrencyCode: usd, Nanos: 30_000_000}, // 0.03
			rate:   "2.5",
			to:     gel,
			want:   &moneypb.Money{CurrencyCode: gel, Nanos: 80_000_000}, // 0.075
		},
		{
			name:   "just above a tie rounds up",
			amount: &moneypb.Money{CurrencyCode: usd, Nanos: 10_000_000}, // 0.01
			rate:   "2.5000001",
			to:     gel,
			want:   &moneypb.Money{CurrencyCode: gel, Nanos: 30_000_000}, // 0.025000001
		},
		{
			name:   "the same currency is returned unchanged whatever the rate",
			amount: &moneypb.Money{CurrencyCode: gel, Units: 12, Nanos: 340_000_000},
			rate:   "3",
			to:     gel,
			want:   &moneypb.Money{CurrencyCode: gel, Units: 12, Nanos: 340_000_000},
		},
	}
}

func TestConvert(t *testing.T) {
	t.Parallel()

	for _, tt := range convertCases() {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			rate, err := money.ParseRate(tt.rate)
			if err != nil {
				t.Fatalf("ParseRate: %v", err)
			}

			got, err := money.Convert(tt.amount, rate, tt.to)
			if err != nil {
				t.Fatalf("Convert: %v", err)
			}

			if !proto.Equal(got, tt.want) {
				t.Errorf("Convert(%v, %s, %s) = %v, want %v", tt.amount, tt.rate, tt.to, got, tt.want)
			}
		})
	}
}

func TestConvert_Fails(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		amount  *moneypb.Money
		rate    *big.Rat
		to      string
		wantErr error
	}{
		{
			name:    "unsupported target currency",
			amount:  &moneypb.Money{CurrencyCode: usd, Units: 1},
			rate:    big.NewRat(1, 1),
			to:      "EUR",
			wantErr: money.ErrUnsupportedCurrency,
		},
		{
			name:    "amount finer than its currency's minor unit",
			amount:  &moneypb.Money{CurrencyCode: usd, Nanos: 1_000_000},
			rate:    big.NewRat(1, 1),
			to:      gel,
			wantErr: money.ErrSubMinorPrecision,
		},
		{
			name:    "no rate",
			amount:  &moneypb.Money{CurrencyCode: usd, Units: 1},
			to:      gel,
			wantErr: money.ErrInvalidRate,
		},
		{
			name:    "result too large",
			amount:  &moneypb.Money{CurrencyCode: usd, Units: 90_000_000_000_000_000},
			rate:    big.NewRat(1000, 1),
			to:      omr,
			wantErr: money.ErrAmountOverflow,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if _, err := money.Convert(tt.amount, tt.rate, tt.to); !errors.Is(err, tt.wantErr) {
				t.Errorf("Convert error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}
