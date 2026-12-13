package exchange_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/majidmvulle/fees-exercise/internal/exchange"
)

const (
	gel = "GEL"
	usd = "USD"
)

// published and nextUpdate are the times the fake provider reports.
var (
	published  = time.Date(2026, 12, 13, 0, 2, 32, 0, time.UTC)
	nextUpdate = published.Add(24 * time.Hour)
)

// fakeProvider answers like the open endpoint and counts the requests it gets.
type fakeProvider struct {
	requests atomic.Int32
	status   int
	body     string
}

func (f *fakeProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.requests.Add(1)

	if r.URL.Path != "/v6/latest/USD" {
		w.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprint(w, `{"result":"error","error-type":"unsupported-code"}`)

		return
	}

	w.WriteHeader(f.status)
	_, _ = fmt.Fprint(w, f.body)
}

func newProvider(t *testing.T, status int, body string, now func() time.Time) (*exchange.OpenERAPI, *fakeProvider) {
	t.Helper()

	fake := &fakeProvider{status: status, body: body}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)

	return exchange.NewOpenERAPI(server.URL+"/v6/", server.Client(), now), fake
}

func successBody() string {
	return fmt.Sprintf(`{"result":"success","time_last_update_unix":%d,"time_next_update_unix":%d,`+
		`"base_code":"USD","rates":{"USD":1,"GEL":2.594149,"OMR":0.384497,"XYZ":1e-05}}`,
		published.Unix(), nextUpdate.Unix())
}

func TestOpenERAPI_Rate(t *testing.T) {
	t.Parallel()

	provider, _ := newProvider(t, http.StatusOK, successBody(), func() time.Time { return published })

	tests := []struct {
		to   string
		want string
	}{
		{to: gel, want: "2.594149"},
		{to: "OMR", want: "0.384497"},
		{to: usd, want: "1"},
		{to: "XYZ", want: "0.00001"},
	}

	for _, tt := range tests {
		rate, err := provider.Rate(context.Background(), usd, tt.to)
		if err != nil {
			t.Fatalf("Rate(USD, %s): %v", tt.to, err)
		}

		if rate.Value != tt.want || !rate.PublishedAt.Equal(published) {
			t.Errorf("Rate(USD, %s) = %+v, want %s published at %s", tt.to, rate, tt.want, published)
		}
	}
}

func TestOpenERAPI_KeepsRatesUntilTheProvidersNextUpdate(t *testing.T) {
	t.Parallel()

	var now atomic.Pointer[time.Time]

	start := published
	now.Store(&start)

	provider, fake := newProvider(t, http.StatusOK, successBody(), func() time.Time { return *now.Load() })

	for range 3 {
		if _, err := provider.Rate(context.Background(), usd, gel); err != nil {
			t.Fatalf("Rate: %v", err)
		}
	}

	if got := fake.requests.Load(); got != 1 {
		t.Errorf("requests before the next update = %d, want 1", got)
	}

	later := nextUpdate.Add(time.Second)
	now.Store(&later)

	if _, err := provider.Rate(context.Background(), usd, gel); err != nil {
		t.Fatalf("Rate: %v", err)
	}

	if got := fake.requests.Load(); got != 2 {
		t.Errorf("requests after the next update = %d, want 2", got)
	}
}

func TestOpenERAPI_Fails(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		status  int
		body    string
		from    string
		to      string
		wantErr error
	}{
		{name: "currency the provider does not quote", status: http.StatusOK, body: successBody(),
			from: usd, to: "AAA", wantErr: exchange.ErrUnsupportedPair},
		{name: "base currency the provider does not quote", status: http.StatusOK, body: successBody(),
			from: "AAA", to: usd, wantErr: exchange.ErrUnsupportedPair},
		{name: "provider error", status: http.StatusOK, body: `{"result":"error","error-type":"quota-reached"}`,
			from: usd, to: gel, wantErr: exchange.ErrUnavailable},
		{name: "server error", status: http.StatusBadGateway, body: `bad gateway`,
			from: usd, to: gel, wantErr: exchange.ErrUnavailable},
		{name: "garbled answer", status: http.StatusOK, body: `{"result":`,
			from: usd, to: gel, wantErr: exchange.ErrUnavailable},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			provider, _ := newProvider(t, tt.status, tt.body, time.Now)

			if _, err := provider.Rate(context.Background(), tt.from, tt.to); !errors.Is(err, tt.wantErr) {
				t.Errorf("Rate(%s, %s) error = %v, want %v", tt.from, tt.to, err, tt.wantErr)
			}
		})
	}
}

func TestOpenERAPI_UnreachableProviderIsUnavailable(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()

	provider := exchange.NewOpenERAPI(server.URL, server.Client(), time.Now)

	if _, err := provider.Rate(context.Background(), usd, gel); !errors.Is(err, exchange.ErrUnavailable) {
		t.Errorf("Rate error = %v, want %v", err, exchange.ErrUnavailable)
	}
}
