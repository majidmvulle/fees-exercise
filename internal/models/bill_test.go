package models_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/majidmvulle/fees-exercise/internal/models"
)

func TestBillID(t *testing.T) {
	t.Parallel()

	periodStart := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	dubai := time.FixedZone("GST", 4*60*60)

	id := models.BillID("cust_42", periodStart)

	if id.Version() != 5 {
		t.Errorf("BillID version = %d, want 5", id.Version())
	}

	if again := models.BillID("cust_42", periodStart); again != id {
		t.Errorf("BillID is not deterministic: %s then %s", id, again)
	}

	if sameInstant := models.BillID("cust_42", periodStart.In(dubai)); sameInstant != id {
		t.Errorf("BillID depends on the time zone: %s for UTC, %s for GST", id, sameInstant)
	}

	others := map[string]struct {
		customerID  string
		periodStart time.Time
	}{
		"other customer": {customerID: "cust_43", periodStart: periodStart},
		"other period":   {customerID: "cust_42", periodStart: periodStart.AddDate(0, 1, 0)},
		"joined fields":  {customerID: "cust_4", periodStart: periodStart},
	}

	for name, other := range others {
		if models.BillID(other.customerID, other.periodStart) == id {
			t.Errorf("%s: BillID collides with %s", name, id)
		}
	}
}

func TestBill_CloseAt(t *testing.T) {
	t.Parallel()

	bill := models.Bill{
		PeriodEnd:        time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		CloseGracePeriod: 24 * time.Hour,
	}

	if want := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC); !bill.CloseAt().Equal(want) {
		t.Errorf("CloseAt() = %s, want %s", bill.CloseAt(), want)
	}
}

func TestMoney_JSONRoundTrip(t *testing.T) {
	t.Parallel()

	amounts := []models.Money{mustMoney(t, 1234, models.CurrencyOMR), mustMoney(t, -150, models.CurrencyUSD), {}}

	for _, original := range amounts {
		encoded, err := json.Marshal(original)
		if err != nil {
			t.Fatalf("Marshal(%v): %v", original, err)
		}

		var decoded models.Money
		if err := json.Unmarshal(encoded, &decoded); err != nil {
			t.Fatalf("Unmarshal(%s): %v", encoded, err)
		}

		if decoded != original {
			t.Errorf("round trip of %s = %v, want %v", encoded, decoded, original)
		}
	}
}

func TestMoney_UnmarshalJSONRejectsBadInput(t *testing.T) {
	t.Parallel()

	for _, input := range []string{`{"minor_units":100,"currency":"EUR"}`, `{"minor_units":100}`, `"USD 1.00"`} {
		var money models.Money
		if err := json.Unmarshal([]byte(input), &money); err == nil {
			t.Errorf("Unmarshal(%s) = %v, want an error", input, money)
		}
	}
}
