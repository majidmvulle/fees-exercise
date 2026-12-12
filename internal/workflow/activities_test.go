package workflow_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"go.temporal.io/sdk/temporal"
	"go.uber.org/mock/gomock"

	"github.com/majidmvulle/fees-exercise/internal/models"
	"github.com/majidmvulle/fees-exercise/internal/workflow"
)

func TestActivities_PassWritesToTheStore(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	store := NewMockBillStore(ctrl)
	activities := workflow.NewActivities(store, NewMockPaymentProvider(ctrl))

	bill := newBillTest(t).input.Bill
	item := lineItem(t, "fee-1", "Wire fee", 1500)
	total := usd(t, 1500)
	ids := []uuid.UUID{item.ID}

	gomock.InOrder(
		store.EXPECT().InsertBill(gomock.Any(), bill).Return(nil),
		store.EXPECT().RecordLineItem(gomock.Any(), item, total, int64(1)).Return(nil),
		store.EXPECT().FinaliseBill(gomock.Any(), bill, ids).Return(nil),
		store.EXPECT().RecordBillCharge(gomock.Any(), bill).Return(nil),
	)

	ctx := t.Context()

	if err := activities.RecordBill(ctx, bill); err != nil {
		t.Errorf("RecordBill: %v", err)
	}

	input := workflow.RecordLineItemInput{LineItem: item, Total: total, LineItemCount: 1}
	if err := activities.RecordLineItem(ctx, input); err != nil {
		t.Errorf("RecordLineItem: %v", err)
	}

	if err := activities.FinaliseBill(ctx, workflow.FinaliseBillInput{Bill: bill, LineItemIDs: ids}); err != nil {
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
	bill := newBillTest(t).input.Bill

	store.EXPECT().InsertBill(gomock.Any(), gomock.Any()).Return(errDatabase)
	store.EXPECT().RecordLineItem(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(errDatabase)
	store.EXPECT().FinaliseBill(gomock.Any(), gomock.Any(), gomock.Any()).Return(errDatabase)
	store.EXPECT().RecordBillCharge(gomock.Any(), gomock.Any()).Return(errDatabase)

	ctx := t.Context()
	calls := map[string]error{
		"RecordBill":       activities.RecordBill(ctx, bill),
		"RecordLineItem":   activities.RecordLineItem(ctx, workflow.RecordLineItemInput{}),
		"FinaliseBill":     activities.FinaliseBill(ctx, workflow.FinaliseBillInput{Bill: bill}),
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

	errTimeout := errors.New("provider timed out")

	tests := []struct {
		name         string
		chargeErr    error
		wantErr      bool
		wantDeclined bool
	}{
		{name: "charged"},
		{name: "declined, not retried", chargeErr: fmt.Errorf("card: %w", workflow.ErrPaymentDeclined), wantErr: true,
			wantDeclined: true},
		{name: "transient, retried", chargeErr: errTimeout, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctrl := gomock.NewController(t)
			payments := NewMockPaymentProvider(ctrl)
			activities := workflow.NewActivities(NewMockBillStore(ctrl), payments)
			bill := newBillTest(t).input.Bill

			payments.EXPECT().Charge(gomock.Any(), bill).Return(tt.chargeErr)

			err := activities.ChargeBill(context.Background(), bill)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ChargeBill error = %v, want error %t", err, tt.wantErr)
			}

			var appErr *temporal.ApplicationError

			declined := errors.As(err, &appErr) && appErr.Type() == workflow.ErrorTypePaymentDeclined && appErr.NonRetryable()
			if declined != tt.wantDeclined {
				t.Errorf("ChargeBill error = %v, want non-retryable %s: %t", err, workflow.ErrorTypePaymentDeclined,
					tt.wantDeclined)
			}
		})
	}
}

func TestWorkflowID(t *testing.T) {
	t.Parallel()

	id := models.BillID(customerID, startTime)
	if got, want := workflow.WorkflowID(id), "bill-"+id.String(); got != want {
		t.Errorf("WorkflowID = %q, want %q", got, want)
	}
}
