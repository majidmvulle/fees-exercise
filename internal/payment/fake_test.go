package payment_test

import (
	"errors"
	"testing"

	feesv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/v1"
	"github.com/majidmvulle/fees-exercise/internal/payment"
	"github.com/majidmvulle/fees-exercise/internal/workflow"
)

func TestFake_Charge(t *testing.T) {
	t.Parallel()

	tests := []struct {
		customerID   string
		wantErr      bool
		wantDeclined bool
	}{
		{customerID: "cust_42"},
		{customerID: payment.DeclinedPrefix + "42", wantErr: true, wantDeclined: true},
		{customerID: payment.UnavailablePrefix + "42", wantErr: true},
		{customerID: "cust_" + payment.DeclinedPrefix}, // Only a prefix counts.
	}

	for _, tt := range tests {
		t.Run(tt.customerID, func(t *testing.T) {
			t.Parallel()

			err := payment.NewFake().Charge(t.Context(), &feesv1.Bill{Id: "bill-1", CustomerId: tt.customerID})

			if (err != nil) != tt.wantErr {
				t.Fatalf("Charge error = %v, want error %t", err, tt.wantErr)
			}

			if declined := errors.Is(err, workflow.ErrPaymentDeclined); declined != tt.wantDeclined {
				t.Errorf("Charge error = %v, want declined %t", err, tt.wantDeclined)
			}
		})
	}
}
