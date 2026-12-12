package workflow_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.uber.org/mock/gomock"
	"google.golang.org/protobuf/proto"

	workflowv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/workflow/v1"
	"github.com/majidmvulle/fees-exercise/internal/workflow"
)

func TestActivities_PassWritesToTheStore(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	store := NewMockBillStore(ctrl)
	activities := workflow.NewActivities(store, NewMockPaymentProvider(ctrl))

	bill := newBill(t)
	item := lineItem(t, "fee-1", "Wire fee", 1500)
	total := usdAmount(t, 1500)
	ids := []string{item.GetId()}

	gomock.InOrder(
		store.EXPECT().InsertBill(gomock.Any(), protoEq(bill)).Return(nil),
		store.EXPECT().RecordLineItem(gomock.Any(), protoEq(item), protoEq(total), int64(1)).Return(nil),
		store.EXPECT().FinaliseBill(gomock.Any(), protoEq(bill), ids).Return(nil),
		store.EXPECT().RecordBillCharge(gomock.Any(), protoEq(bill)).Return(nil),
	)

	ctx := t.Context()

	if err := activities.RecordBill(ctx, bill); err != nil {
		t.Errorf("RecordBill: %v", err)
	}

	input := &workflowv1.RecordLineItemInput{LineItem: item, Total: total, LineItemCount: 1}
	if err := activities.RecordLineItem(ctx, input); err != nil {
		t.Errorf("RecordLineItem: %v", err)
	}

	if err := activities.FinaliseBill(ctx, &workflowv1.FinaliseBillInput{Bill: bill, LineItemIds: ids}); err != nil {
		t.Errorf("FinaliseBill: %v", err)
	}

	if err := activities.RecordBillCharge(ctx, bill); err != nil {
		t.Errorf("RecordBillCharge: %v", err)
	}
}

func TestActivities_ReturnStoreErrors(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	store := NewMockBillStore(ctrl)
	activities := workflow.NewActivities(store, NewMockPaymentProvider(ctrl))
	bill := newBill(t)

	store.EXPECT().InsertBill(gomock.Any(), gomock.Any()).Return(errDatabase)
	store.EXPECT().RecordLineItem(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(errDatabase)
	store.EXPECT().FinaliseBill(gomock.Any(), gomock.Any(), gomock.Any()).Return(errDatabase)
	store.EXPECT().RecordBillCharge(gomock.Any(), gomock.Any()).Return(errDatabase)

	ctx := t.Context()
	calls := map[string]error{
		"RecordBill":       activities.RecordBill(ctx, bill),
		"RecordLineItem":   activities.RecordLineItem(ctx, &workflowv1.RecordLineItemInput{}),
		"FinaliseBill":     activities.FinaliseBill(ctx, &workflowv1.FinaliseBillInput{Bill: bill}),
		"RecordBillCharge": activities.RecordBillCharge(ctx, bill),
	}

	for name, err := range calls {
		if !errors.Is(err, errDatabase) {
			t.Errorf("%s error = %v, want it to wrap %v", name, err, errDatabase)
		}
	}
}

func TestActivities_ChargeBill(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		chargeErr    error
		wantErr      bool
		wantDeclined bool
	}{
		{name: "charged"},
		{
			name: "declined, not retried", chargeErr: fmt.Errorf("card: %w", workflow.ErrPaymentDeclined),
			wantErr: true, wantDeclined: true,
		},
		{name: "transient, retried", chargeErr: errors.New("provider timed out"), wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctrl := gomock.NewController(t)
			payments := NewMockPaymentProvider(ctrl)
			activities := workflow.NewActivities(NewMockBillStore(ctrl), payments)
			bill := newBill(t)

			payments.EXPECT().Charge(gomock.Any(), protoEq(bill)).Return(tt.chargeErr)

			err := activities.ChargeBill(t.Context(), bill)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ChargeBill error = %v, want error %t", err, tt.wantErr)
			}

			var appErr *temporal.ApplicationError

			declined := errors.As(err, &appErr) && appErr.Type() == workflow.ErrorTypePaymentDeclined &&
				appErr.NonRetryable()
			if declined != tt.wantDeclined {
				t.Errorf("ChargeBill error = %v, want non-retryable %s: %t", err, workflow.ErrorTypePaymentDeclined,
					tt.wantDeclined)
			}
		})
	}
}

func TestBillID(t *testing.T) {
	t.Parallel()

	periodStart := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	dubai := time.FixedZone("GST", 4*60*60)

	id := workflow.BillID(customerID, usd, periodStart)

	if len(id) != 36 || id[14] != '5' {
		t.Errorf("BillID = %q, want a UUIDv5", id)
	}

	if again := workflow.BillID(customerID, usd, periodStart); again != id {
		t.Errorf("BillID is not deterministic: %s then %s", id, again)
	}

	if sameInstant := workflow.BillID(customerID, usd, periodStart.In(dubai)); sameInstant != id {
		t.Errorf("BillID depends on the time zone: %s for UTC, %s for GST", id, sameInstant)
	}

	others := map[string]string{
		"other customer": workflow.BillID("cust_43", usd, periodStart),
		"other currency": workflow.BillID(customerID, "GEL", periodStart),
		"other period":   workflow.BillID(customerID, usd, periodStart.AddDate(0, 1, 0)),
		"joined fields":  workflow.BillID("cust_4", "2USD", periodStart),
	}

	for name, other := range others {
		if other == id {
			t.Errorf("%s: BillID collides with %s", name, id)
		}
	}
}

func TestWorkflowID(t *testing.T) {
	t.Parallel()

	id := workflow.BillID(customerID, usd, startTime)
	if got, want := workflow.WorkflowID(id), "bill-"+id; got != want {
		t.Errorf("WorkflowID = %q, want %q", got, want)
	}
}

// protoEq matches a protobuf message equal to want.
func protoEq(want proto.Message) gomock.Matcher {
	return gomock.Cond(func(got any) bool {
		message, ok := got.(proto.Message)

		return ok && proto.Equal(message, want)
	})
}
