package openerapi_test

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/majidmvulle/fees-exercise/internal/client/openerapi"
)

const usd = "USD"

// published and nextUpdate are the times the fake endpoint reports.
var (
	published  = time.Date(2026, 12, 13, 0, 2, 32, 0, time.UTC)
	nextUpdate = published.Add(24 * time.Hour)
)

func successBody() string {
	return fmt.Sprintf(`{"result":"success","time_last_update_unix":%d,"time_next_update_unix":%d,`+
		`"base_code":"USD","rates":{"USD":1,"GEL":2.594149,"OMR":0.384497,"XYZ":1e-05,"BAD":0}}`,
		published.Unix(), nextUpdate.Unix())
}

// newClient returns a client of a fake endpoint that answers /v6/latest/USD with status and body, and anything else
// as a currency it does not quote.
func newClient(t *testing.T, status int, body string) *openerapi.Client {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v6/latest/USD" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprint(w, `{"result":"error","error-type":"unsupported-code"}`)

			return
		}

		w.WriteHeader(status)
		_, _ = fmt.Fprint(w, body)
	}))
	t.Cleanup(server.Close)

	return openerapi.NewClient(server.URL+"/v6/", server.Client())
}

func TestClient_Latest(t *testing.T) {
	t.Parallel()

	latest, err := newClient(t, http.StatusOK, successBody()).Latest(t.Context(), usd)
	if err != nil {
		t.Fatalf("Latest: %v", err)
	}

	want := map[string]string{usd: "1", "GEL": "2.594149", "OMR": "0.384497", "XYZ": "0.00001"}
	if fmt.Sprint(latest.Rates) != fmt.Sprint(want) {
		t.Errorf("rates = %v, want %v (exponents written out, non-positive rates dropped)", latest.Rates, want)
	}

	if !latest.LastUpdate.Equal(published) || !latest.NextUpdate.Equal(nextUpdate) {
		t.Errorf("updates = %s and %s, want %s and %s", latest.LastUpdate, latest.NextUpdate, published, nextUpdate)
	}
}

func TestClient_LatestFails(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		status  int
		body    string
		base    string
		wantErr error
	}{
		{name: "base the endpoint does not quote", status: http.StatusOK, body: successBody(), base: "AAA",
			wantErr: openerapi.ErrUnsupportedCode},
		{name: "endpoint error", status: http.StatusOK, body: `{"result":"error","error-type":"quota-reached"}`,
			base: usd, wantErr: openerapi.ErrRequestFailed},
		{name: "server error", status: http.StatusBadGateway, body: `bad gateway`, base: usd,
			wantErr: openerapi.ErrRequestFailed},
		{name: "garbled answer", status: http.StatusOK, body: `{"result":`, base: usd,
			wantErr: openerapi.ErrRequestFailed},
		{name: "rates of another base", status: http.StatusOK,
			body: `{"result":"success","base_code":"EUR","rates":{"USD":1.05}}`, base: usd,
			wantErr: openerapi.ErrRequestFailed},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if _, err := newClient(t, tt.status, tt.body).Latest(t.Context(), tt.base); !errors.Is(err, tt.wantErr) {
				t.Errorf("Latest(%s) error = %v, want %v", tt.base, err, tt.wantErr)
			}
		})
	}
}

func TestClient_UnreachableEndpointFails(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()

	_, err := openerapi.NewClient(server.URL, server.Client()).Latest(t.Context(), usd)
	if !errors.Is(err, openerapi.ErrRequestFailed) {
		t.Errorf("Latest error = %v, want %v", err, openerapi.ErrRequestFailed)
	}
}
