package exchange_test

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/mock/gomock"

	"github.com/majidmvulle/fees-exercise/internal/client/openerapi"
	"github.com/majidmvulle/fees-exercise/internal/exchange"
)

const (
	gel = "GEL"
	usd = "USD"
	omr = "OMR"
)

// published and nextUpdate are the times the mocked endpoint reports.
var (
	published  = time.Date(2026, 12, 13, 0, 2, 32, 0, time.UTC)
	nextUpdate = published.Add(24 * time.Hour)
)

func usdRates() *openerapi.Latest {
	return &openerapi.Latest{
		Rates:      map[string]string{usd: "1", gel: "2.594149", omr: "0.384497"},
		LastUpdate: published,
		NextUpdate: nextUpdate,
	}
}

// partialUSDRates is a degraded answer: it lacks OMR, which the service bills in.
func partialUSDRates() *openerapi.Latest {
	latest := usdRates()
	delete(latest.Rates, omr)

	return latest
}

func TestOpenERAPI_Rate(t *testing.T) {
	t.Parallel()

	client := NewMockLatestRates(gomock.NewController(t))
	client.EXPECT().Latest(gomock.Any(), usd).Return(usdRates(), nil)

	rate, err := exchange.NewOpenERAPI(client, func() time.Time { return published }).Rate(t.Context(), usd, gel)
	if err != nil {
		t.Fatalf("Rate: %v", err)
	}

	if want := (exchange.Rate{Value: "2.594149", PublishedAt: published}); rate != want {
		t.Errorf("Rate = %+v, want %+v", rate, want)
	}
}

func TestOpenERAPI_KeepsRatesUntilTheNextUpdate(t *testing.T) {
	t.Parallel()

	var now atomic.Pointer[time.Time]

	start := published
	now.Store(&start)

	client := NewMockLatestRates(gomock.NewController(t))
	provider := exchange.NewOpenERAPI(client, func() time.Time { return *now.Load() })

	client.EXPECT().Latest(gomock.Any(), usd).Return(usdRates(), nil).Times(1)

	for range 3 {
		if _, err := provider.Rate(t.Context(), usd, gel); err != nil {
			t.Fatalf("Rate: %v", err)
		}
	}

	later := nextUpdate.Add(time.Second)
	now.Store(&later)

	client.EXPECT().Latest(gomock.Any(), usd).Return(usdRates(), nil).Times(1)

	if _, err := provider.Rate(t.Context(), usd, gel); err != nil {
		t.Fatalf("Rate: %v", err)
	}
}

func TestOpenERAPI_KeepsRatesWithoutANextUpdateForAWhile(t *testing.T) {
	t.Parallel()

	client := NewMockLatestRates(gomock.NewController(t))
	provider := exchange.NewOpenERAPI(client, func() time.Time { return published })

	noNextUpdate := usdRates()
	noNextUpdate.NextUpdate = time.Time{}
	client.EXPECT().Latest(gomock.Any(), usd).Return(noNextUpdate, nil).Times(1)

	for range 2 {
		if _, err := provider.Rate(t.Context(), usd, gel); err != nil {
			t.Fatalf("Rate: %v", err)
		}
	}
}

func TestOpenERAPI_DoesNotKeepAPartialAnswer(t *testing.T) {
	t.Parallel()

	client := NewMockLatestRates(gomock.NewController(t))
	client.EXPECT().Latest(gomock.Any(), usd).Return(partialUSDRates(), nil).Times(2)

	provider := exchange.NewOpenERAPI(client, func() time.Time { return published })

	if _, err := provider.Rate(t.Context(), usd, omr); !errors.Is(err, exchange.ErrUnavailable) {
		t.Errorf("Rate(USD, OMR) error = %v, want %v", err, exchange.ErrUnavailable)
	}

	if _, err := provider.Rate(t.Context(), usd, gel); err != nil {
		t.Errorf("Rate(USD, GEL): %v", err)
	}
}

func TestOpenERAPI_Fails(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		from, to  string
		clientErr error
		wantErr   error
	}{
		{name: "quoted currency without the target", from: usd, to: "AAA", wantErr: exchange.ErrUnsupportedPair},
		{name: "base the endpoint does not quote", from: "AAA", to: usd, clientErr: openerapi.ErrUnsupportedCode,
			wantErr: exchange.ErrUnsupportedPair},
		{name: "failed request", from: usd, to: gel, clientErr: openerapi.ErrRequestFailed,
			wantErr: exchange.ErrUnavailable},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			client := NewMockLatestRates(gomock.NewController(t))
			if tt.clientErr != nil {
				client.EXPECT().Latest(gomock.Any(), tt.from).Return(nil, tt.clientErr)
			} else {
				client.EXPECT().Latest(gomock.Any(), tt.from).Return(usdRates(), nil)
			}

			_, err := exchange.NewOpenERAPI(client, time.Now).Rate(t.Context(), tt.from, tt.to)
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("Rate(%s, %s) error = %v, want %v", tt.from, tt.to, err, tt.wantErr)
			}
		})
	}
}
