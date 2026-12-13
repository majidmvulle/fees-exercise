package exchange_test

import (
	"testing"
	"time"

	"github.com/majidmvulle/fees-exercise/internal/config"
	"github.com/majidmvulle/fees-exercise/internal/exchange"
)

func TestNew(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		settings config.ExchangeRates
		wantErr  bool
	}{
		{
			name: "open endpoint",
			settings: config.ExchangeRates{
				Provider: exchange.ProviderOpenERAPI, OpenERAPI: config.OpenERAPI{BaseURL: "https://example.test/v6"},
			},
		},
		{name: "open endpoint without its address", settings: config.ExchangeRates{Provider: exchange.ProviderOpenERAPI},
			wantErr: true},
		{name: "unknown provider", settings: config.ExchangeRates{Provider: "other"}, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			provider, err := exchange.New(tt.settings, time.Now)
			if (err != nil) != tt.wantErr || (provider == nil) != tt.wantErr {
				t.Errorf("New = %v, %v; want an error %t", provider, err, tt.wantErr)
			}
		})
	}
}
