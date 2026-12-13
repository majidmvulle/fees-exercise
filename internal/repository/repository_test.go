package repository_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/uuid"
	moneypb "google.golang.org/genproto/googleapis/type/money"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
	"sdk.encore.dev/v2/encoretest"

	storagev1 "github.com/majidmvulle/fees-exercise/gen/go/fees/storage/v1"
	feesv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/v1"
	"github.com/majidmvulle/fees-exercise/internal/money"
	"github.com/majidmvulle/fees-exercise/internal/repository"
)

const (
	usd      = "USD"
	customer = "cust_1"
	// closedKey is how bills and bills_events store a closed bill's status and its closed event.
	closedKey = "closed"
)

var december = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

// billEvent is one row of bills_events, without its IDs and recording time.
type billEvent struct {
	Event         string
	Status        string
	CloseReason   string
	ChargeStatus  string
	TotalMinor    int64
	LineItemCount int64
	OccurredAt    time.Time
}

func TestEnumKeys_EveryValueHasAUniqueKey(t *testing.T) {
	t.Parallel()

	enums := feesv1.File_fees_v1_bill_proto.Enums()
	for i := range enums.Len() {
		enum := enums.Get(i)
		seen := map[string]protoreflect.Name{}

		for j := range enum.Values().Len() {
			value := enum.Values().Get(j)
			key, _ := proto.GetExtension(value.Options(), feesv1.E_Key).(string)

			switch {
			case value.Number() == 0 && key != "":
				t.Errorf("%s is the zero value but has key %q", value.FullName(), key)
			case value.Number() != 0 && key == "":
				t.Errorf("%s has no key", value.FullName())
			case key != "" && seen[key] != "":
				t.Errorf("%s and %s share key %q", seen[key], value.Name(), key)
			}

			seen[key] = value.Name()
		}
	}
}

func TestStore_InsertBillThenGetBill(t *testing.T) {
	t.Parallel()

	ctx, store := begin(t)
	bill := openBill(t, customer, december, usd)

	mustInsert(ctx, t, store, bill)
	mustInsert(ctx, t, store, bill) // A retried insert changes nothing.

	assertStoredBill(ctx, t, store, bill)
}

func TestStore_GetBillReportsAMissingBill(t *testing.T) {
	t.Parallel()

	ctx, store := begin(t)

	if _, err := store.GetBill(ctx, uuid.NewString()); !errors.Is(err, repository.ErrNotFound) {
		t.Errorf("GetBill error = %v, want %v", err, repository.ErrNotFound)
	}
}

func TestStore_RecordLineItemSetsTheTotal(t *testing.T) {
	t.Parallel()

	ctx, store := begin(t)
	bill := openBill(t, customer, december, usd)
	mustInsert(ctx, t, store, bill)

	first := lineItem(t, bill, "fee-1", 1500)
	second := lineItem(t, bill, "fee-2", 250)

	mustRecord(ctx, t, store, first, 1500, 1)
	mustRecord(ctx, t, store, first, 1500, 1) // A retry stores nothing new.
	mustRecord(ctx, t, store, second, 1750, 2)
	mustRecord(ctx, t, store, first, 1500, 1) // A late retry of an older write keeps the newer total.

	bill.Total, bill.LineItemCount = usdAmount(t, 1750), 2
	assertStoredBill(ctx, t, store, bill)
	assertStoredLineItems(ctx, t, store, bill.GetId(), first, second)
}

func TestStore_RecordLineItemKeepsTheConversion(t *testing.T) {
	t.Parallel()

	ctx, store := begin(t)
	bill := openBill(t, customer, december, usd)
	mustInsert(ctx, t, store, bill)

	converted := lineItem(t, bill, "fee-1", 385)
	converted.OriginalAmount = &moneypb.Money{CurrencyCode: "OMR", Units: 1, Nanos: 481_000_000}
	converted.ExchangeRate = "2.6007999"
	converted.ExchangeRateAt = timestamppb.New(december.Add(-time.Hour))

	// Accepted by a worker from before conversion existed: no original amount or rate, as it was in the bill's
	// currency.
	legacy := lineItem(t, bill, "fee-2", 250)
	legacy.OriginalAmount, legacy.ExchangeRate = nil, ""

	mustRecord(ctx, t, store, converted, 385, 1)
	mustRecord(ctx, t, store, legacy, 635, 2)

	legacy.OriginalAmount, legacy.ExchangeRate = usdAmount(t, 250), "1"
	assertStoredLineItems(ctx, t, store, bill.GetId(), converted, legacy)
}

func TestStore_RecordLineItemReplacesARowStoredUnderTheSameKey(t *testing.T) {
	t.Parallel()

	ctx, store := begin(t)
	bill := openBill(t, customer, december, usd)
	mustInsert(ctx, t, store, bill)

	// The first write committed, but the workflow saw it fail; the client's retry gets a new ID.
	orphan := lineItem(t, bill, "fee-1", 1500)
	mustRecord(ctx, t, store, orphan, 1500, 1)

	retried := lineItem(t, bill, "fee-1", 1500)
	mustRecord(ctx, t, store, retried, 1500, 1)

	assertStoredLineItems(ctx, t, store, bill.GetId(), retried)
}

func TestStore_FinaliseBillClosesItAndDropsOrphans(t *testing.T) {
	t.Parallel()

	ctx, store := begin(t)
	bill := openBill(t, customer, december, usd)
	mustInsert(ctx, t, store, bill)

	kept := lineItem(t, bill, "fee-1", 1500)
	orphan := lineItem(t, bill, "fee-2", 250)
	mustRecord(ctx, t, store, kept, 1500, 1)
	mustRecord(ctx, t, store, orphan, 1750, 2)

	closed := closeBill(t, bill, 1500, 1)
	mustFinalise(ctx, t, store, closed, kept.GetId())
	mustFinalise(ctx, t, store, closed, kept.GetId()) // Retried until it succeeds, so it must be repeatable.

	assertStoredBill(ctx, t, store, closed)
	assertStoredLineItems(ctx, t, store, bill.GetId(), kept)
}

func TestStore_RecordLineItemLeavesAClosedBillAlone(t *testing.T) {
	t.Parallel()

	ctx, store := begin(t)
	bill := openBill(t, customer, december, usd)
	mustInsert(ctx, t, store, bill)

	kept := lineItem(t, bill, "fee-1", 1500)
	mustRecord(ctx, t, store, kept, 1500, 1)

	closed := closeBill(t, bill, 1500, 1)
	mustFinalise(ctx, t, store, closed, kept.GetId())

	// An attempt Temporal had already given up on commits after the close.
	late := lineItem(t, bill, "fee-2", 250)
	if err := store.RecordLineItem(ctx, late, usdAmount(t, 1750), 2); !errors.Is(err, repository.ErrBillClosed) {
		t.Errorf("RecordLineItem on a closed bill: error = %v, want ErrBillClosed", err)
	}

	assertStoredBill(ctx, t, store, closed)
	assertStoredLineItems(ctx, t, store, bill.GetId(), kept)
}

func TestStore_FinaliseBillWithNoLineItemsDropsEveryOrphan(t *testing.T) {
	t.Parallel()

	ctx, store := begin(t)
	bill := openBill(t, customer, december, usd)
	mustInsert(ctx, t, store, bill)
	mustRecord(ctx, t, store, lineItem(t, bill, "fee-1", 1500), 1500, 1)

	mustFinalise(ctx, t, store, closeBill(t, bill, 0, 0))

	assertStoredLineItems(ctx, t, store, bill.GetId())
}

func TestStore_RecordBillChargeSurvivesALateFinaliseRetry(t *testing.T) {
	t.Parallel()

	ctx, store := begin(t)
	bill := openBill(t, customer, december, usd)
	mustInsert(ctx, t, store, bill)

	closed := closeBill(t, bill, 0, 0)
	mustFinalise(ctx, t, store, closed)

	charged := proto.CloneOf(closed)
	charged.ChargeStatus = feesv1.ChargeStatus_CHARGE_STATUS_SUCCEEDED
	charged.ChargeCompletedAt = timestamppb.New(december.AddDate(0, 1, 2))

	if err := store.RecordBillCharge(ctx, charged); err != nil {
		t.Fatalf("RecordBillCharge: %v", err)
	}

	mustFinalise(ctx, t, store, closed)
	assertStoredBill(ctx, t, store, charged)
}

func TestStore_RecordBillChargeKeepsAFinalOutcome(t *testing.T) {
	t.Parallel()

	ctx, store := begin(t)
	bill := openBill(t, customer, december, usd)
	mustInsert(ctx, t, store, bill)

	closed := closeBill(t, bill, 0, 0)
	mustFinalise(ctx, t, store, closed)

	succeeded := proto.CloneOf(closed)
	succeeded.ChargeStatus = feesv1.ChargeStatus_CHARGE_STATUS_SUCCEEDED
	succeeded.ChargeCompletedAt = timestamppb.New(december.AddDate(0, 1, 2))

	failed := proto.CloneOf(closed)
	failed.ChargeStatus = feesv1.ChargeStatus_CHARGE_STATUS_FAILED
	failed.ChargeCompletedAt = timestamppb.New(december.AddDate(0, 1, 3))

	for _, outcome := range []*feesv1.Bill{succeeded, succeeded, failed} {
		if err := store.RecordBillCharge(ctx, outcome); err != nil {
			t.Fatalf("RecordBillCharge(%s): %v", outcome.GetChargeStatus(), err)
		}
	}

	assertStoredBill(ctx, t, store, succeeded)
}

func TestStore_RecordBillChargeOfAnOpenBillFails(t *testing.T) {
	t.Parallel()

	ctx, store := begin(t)
	bill := openBill(t, customer, december, usd)
	mustInsert(ctx, t, store, bill)

	charged := proto.CloneOf(bill)
	charged.ChargeStatus = feesv1.ChargeStatus_CHARGE_STATUS_SUCCEEDED
	charged.ChargeCompletedAt = timestamppb.New(december.AddDate(0, 1, 2))

	if err := store.RecordBillCharge(ctx, charged); err == nil {
		t.Error("RecordBillCharge of an open bill succeeded, want the schema to refuse it")
	}

	assertStoredBill(ctx, t, store, bill)
}

func TestSchema_RefusesInconsistentBillStates(t *testing.T) {
	t.Parallel()

	// Each update is applied to a stored bill that is open, or closed with its charge pending.
	tests := []struct {
		name   string
		closed bool
		update string
	}{
		{name: "unknown status", update: `status = 'archived'`},
		{name: "open with a close time", update: `closed_at = now()`},
		{name: "open with a close reason", update: `close_reason = 'requested'`},
		{name: "open with a charge", update: `charge_status = 'pending'`},
		{name: "closed without a reason", update: `status = 'closed', closed_at = now(), charge_status = 'pending'`},
		{name: "closed without a time", update: `status = 'closed', close_reason = 'requested', charge_status = 'pending'`},
		{name: "closed without a charge", update: `status = 'closed', close_reason = 'requested', closed_at = now()`},
		{name: "unknown close reason", closed: true, update: `close_reason = 'bored'`},
		{name: "unknown charge status", closed: true, update: `charge_status = 'refunded'`},
		{name: "outcome without a completion time", closed: true, update: `charge_status = 'succeeded'`},
		{name: "completion time while pending", closed: true, update: `charge_completed_at = now()`},
		{name: "reopened", closed: true, update: `status = 'open'`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctx, store := begin(t)
			bill := openBill(t, customer, december, usd)
			mustInsert(ctx, t, store, bill)

			if tt.closed {
				mustFinalise(ctx, t, store, closeBill(t, bill, 0, 0))
			}

			_, err := repository.DatabaseForTest().Exec(ctx, `update bills set `+tt.update+` where id = $1`, bill.GetId())
			if err == nil {
				t.Errorf("update bills set %s: succeeded, want a check constraint to refuse it", tt.update)
			}
		})
	}
}

func TestStore_RecordsEachLifecycleEventOnce(t *testing.T) {
	t.Parallel()

	ctx, store := begin(t)
	bill := openBill(t, customer, december, usd)
	closed := closeBill(t, bill, 1500, 1)

	charged := proto.CloneOf(closed)
	charged.ChargeStatus = feesv1.ChargeStatus_CHARGE_STATUS_SUCCEEDED
	charged.ChargeCompletedAt = timestamppb.New(closed.GetClosedAt().AsTime().Add(time.Minute))

	failedLater := proto.CloneOf(charged)
	failedLater.ChargeStatus = feesv1.ChargeStatus_CHARGE_STATUS_FAILED

	// Every write is retried, as Temporal may; a late FinaliseBill and a contradicting charge change nothing.
	mustInsert(ctx, t, store, bill)
	mustInsert(ctx, t, store, bill)
	mustRecord(ctx, t, store, lineItem(t, bill, "fee-1", 1500), 1500, 1)
	mustFinalise(ctx, t, store, closed)
	mustFinalise(ctx, t, store, closed)

	for _, outcome := range []*feesv1.Bill{charged, charged, failedLater} {
		if err := store.RecordBillCharge(ctx, outcome); err != nil {
			t.Fatalf("RecordBillCharge(%s): %v", outcome.GetChargeStatus(), err)
		}
	}

	mustFinalise(ctx, t, store, closed)

	want := []billEvent{
		{Event: "opened", Status: "open", OccurredAt: bill.GetCreatedAt().AsTime()},
		{
			Event: closedKey, Status: closedKey, CloseReason: "requested", ChargeStatus: "pending", TotalMinor: 1500,
			LineItemCount: 1, OccurredAt: closed.GetClosedAt().AsTime(),
		},
		{
			Event: "charge_succeeded", Status: closedKey, CloseReason: "requested", ChargeStatus: "succeeded",
			TotalMinor: 1500, LineItemCount: 1, OccurredAt: charged.GetChargeCompletedAt().AsTime(),
		},
	}

	if diff := cmp.Diff(want, storedEvents(ctx, t, bill.GetId())); diff != "" {
		t.Errorf("bill events (-want +got):\n%s", diff)
	}
}

func TestSchema_BillEventsAreAppendOnly(t *testing.T) {
	t.Parallel()

	for _, statement := range []string{
		`update bills_events set event = 'closed' where bill_id = $1`,
		`delete from bills_events where bill_id = $1`,
	} {
		t.Run(statement, func(t *testing.T) {
			t.Parallel()

			ctx, store := begin(t)
			bill := openBill(t, customer, december, usd)
			mustInsert(ctx, t, store, bill)

			if _, err := repository.DatabaseForTest().Exec(ctx, statement, bill.GetId()); err == nil {
				t.Errorf("%s: succeeded, want bills_events to refuse it", statement)
			}
		})
	}
}

func TestStore_WritesToAMissingBillFail(t *testing.T) {
	t.Parallel()

	ctx, store := begin(t)
	closed := closeBill(t, openBill(t, customer, december, usd), 0, 0)

	if err := store.FinaliseBill(ctx, closed, nil); err == nil {
		t.Error("FinaliseBill of a missing bill succeeded")
	}

	if err := store.RecordBillCharge(ctx, closed); err == nil {
		t.Error("RecordBillCharge of a missing bill succeeded")
	}

	if err := store.RecordLineItem(ctx, lineItem(t, closed, "fee-1", 100), usdAmount(t, 100), 1); err == nil {
		t.Error("RecordLineItem of a missing bill succeeded")
	}
}

func TestStore_GetCurrentBill(t *testing.T) {
	t.Parallel()

	ctx, store := begin(t)
	now := december.Add(20 * 24 * time.Hour)

	monthly := openBill(t, customer, december, usd)
	overlapping := openBill(t, customer, december.Add(14*24*time.Hour), "GEL")
	closedLater := openBill(t, customer, december.Add(16*24*time.Hour), usd)
	future := openBill(t, customer, now.Add(time.Hour), usd)
	otherCustomer := openBill(t, "cust_2", december.Add(17*24*time.Hour), usd)

	for _, bill := range []*feesv1.Bill{monthly, overlapping, closedLater, future, otherCustomer} {
		mustInsert(ctx, t, store, bill)
	}

	mustFinalise(ctx, t, store, closeBill(t, closedLater, 0, 0))

	current, err := store.GetCurrentBill(ctx, customer, now)
	if err != nil {
		t.Fatalf("GetCurrentBill: %v", err)
	}

	if current.GetId() != overlapping.GetId() {
		t.Errorf("GetCurrentBill = bill starting %s, want the open bill with the latest start, %s, whatever its "+
			"currency", current.GetPeriodStartAt().AsTime(), overlapping.GetPeriodStartAt().AsTime())
	}

	if _, err := store.GetCurrentBill(ctx, "cust_3", now); !errors.Is(err, repository.ErrNotFound) {
		t.Errorf("GetCurrentBill of a customer with no bills: error = %v, want %v", err, repository.ErrNotFound)
	}
}

func TestStore_GetCurrentBillDuringTheGracePeriod(t *testing.T) {
	t.Parallel()

	ctx, store := begin(t)
	bill := openBill(t, customer, december, usd) // Ends 1 January, with a 24-hour grace period.
	mustInsert(ctx, t, store, bill)

	end := bill.GetPeriodEndAt().AsTime()

	current, err := store.GetCurrentBill(ctx, customer, end.Add(23*time.Hour))
	if err != nil || current.GetId() != bill.GetId() {
		t.Errorf("GetCurrentBill in the grace period = %v, %v; want the bill, which still accepts fees", current, err)
	}

	if _, err := store.GetCurrentBill(ctx, customer, end.Add(24*time.Hour)); !errors.Is(err, repository.ErrNotFound) {
		t.Errorf("GetCurrentBill once the grace period has run out: error = %v, want %v", err, repository.ErrNotFound)
	}

	// Once the next period's bill exists, it is the current one.
	next := openBill(t, customer, end, usd)
	mustInsert(ctx, t, store, next)

	current, err = store.GetCurrentBill(ctx, customer, end.Add(time.Hour))
	if err != nil || current.GetId() != next.GetId() {
		t.Errorf("GetCurrentBill with the next period's bill open = %v, %v; want the next bill", current, err)
	}
}

func TestStore_ListBillsFiltersAndPages(t *testing.T) {
	t.Parallel()

	ctx, store := begin(t)

	var wantUSD []string // cust_1's USD bills, newest period first.

	for month := range 5 {
		bill := openBill(t, customer, december.AddDate(0, month, 0), usd)
		mustInsert(ctx, t, store, bill)
		wantUSD = append([]string{bill.GetId()}, wantUSD...)
	}

	mustInsert(ctx, t, store, openBill(t, customer, december, "GEL"))
	mustInsert(ctx, t, store, openBill(t, "cust_2", december, usd))

	request := &feesv1.ListBillsRequest{CustomerId: customer, CurrencyCode: usd, PageSize: 2}
	got := listAllBills(ctx, t, store, request)

	if diff := cmp.Diff(wantUSD, got); diff != "" {
		t.Errorf("listed bills (-want +got):\n%s", diff)
	}

	all, err := store.ListBills(ctx, &feesv1.ListBillsRequest{})
	if err != nil || len(all.GetBills()) != 7 || all.GetNextPageToken() != "" {
		t.Errorf("ListBills with no filters = %d bills, next %q, %v; want all 7 on one page",
			len(all.GetBills()), all.GetNextPageToken(), err)
	}

	closedOnly, err := store.ListBills(ctx, &feesv1.ListBillsRequest{Status: feesv1.BillStatus_BILL_STATUS_CLOSED})
	if err != nil || len(closedOnly.GetBills()) != 0 {
		t.Errorf("ListBills of closed bills = %d bills, %v; want none", len(closedOnly.GetBills()), err)
	}
}

func TestStore_ListBillsRejectsBadPageTokens(t *testing.T) {
	t.Parallel()

	ctx, store := begin(t)

	for month := range 3 {
		mustInsert(ctx, t, store, openBill(t, customer, december.AddDate(0, month, 0), usd))
	}

	first, err := store.ListBills(ctx, &feesv1.ListBillsRequest{CustomerId: customer, PageSize: 1})
	if err != nil {
		t.Fatalf("ListBills: %v", err)
	}

	tampered := func(change func(token *storagev1.PageToken)) string {
		return tamperedToken(t, first.GetNextPageToken(), change)
	}

	tokens := map[string]*feesv1.ListBillsRequest{
		"other filters": {CustomerId: "cust_2", PageSize: 1, PageToken: first.GetNextPageToken()},
		"not base64":    {CustomerId: customer, PageToken: "!!!"},
		"not a token":   {CustomerId: customer, PageToken: "bm90LWEtdG9rZW4"},
		"other version": {CustomerId: customer, PageToken: tampered(func(token *storagev1.PageToken) {
			token.Version = 2
		})},
		"no sort time": {CustomerId: customer, PageToken: tampered(func(token *storagev1.PageToken) {
			token.AfterTime = nil
		})},
		"id not a UUID": {CustomerId: customer, PageToken: tampered(func(token *storagev1.PageToken) {
			token.AfterId = "not-a-uuid"
		})},
	}

	for name, request := range tokens {
		if _, err := store.ListBills(ctx, request); !errors.Is(err, repository.ErrInvalidPageToken) {
			t.Errorf("%s: error = %v, want %v", name, err, repository.ErrInvalidPageToken)
		}
	}
}

func TestStore_ListBillLineItemsInTheOrderTheWorkflowAddedThem(t *testing.T) {
	t.Parallel()

	ctx, store := begin(t)
	bill := openBill(t, customer, december, usd)
	mustInsert(ctx, t, store, bill)

	// The second item's ID is generated first, as on a worker whose clock runs behind, so ID order is wrong.
	second := lineItem(t, bill, "fee-2", 100)
	first := lineItem(t, bill, "fee-1", 100)
	second.CreatedAt = timestamppb.New(first.GetCreatedAt().AsTime().Add(time.Minute))

	mustRecord(ctx, t, store, first, 100, 1)
	mustRecord(ctx, t, store, second, 200, 2)

	var got []string

	request := &feesv1.ListBillLineItemsRequest{BillId: bill.GetId(), PageSize: 1}

	for {
		page, err := store.ListBillLineItems(ctx, request)
		if err != nil {
			t.Fatalf("ListBillLineItems: %v", err)
		}

		for _, item := range page.GetLineItems() {
			got = append(got, item.GetIdempotencyKey())
		}

		if page.GetNextPageToken() == "" {
			break
		}

		request.PageToken = page.GetNextPageToken()
	}

	if diff := cmp.Diff([]string{"fee-1", "fee-2"}, got); diff != "" {
		t.Errorf("listed line items (-want +got):\n%s", diff)
	}
}

func TestStore_ListBillLineItemsPages(t *testing.T) {
	t.Parallel()

	ctx, store := begin(t)
	bill := openBill(t, customer, december, usd)
	mustInsert(ctx, t, store, bill)

	want := make([]string, 0, 5)

	for i := range 5 {
		item := lineItem(t, bill, fmt.Sprintf("fee-%d", i), 100)
		mustRecord(ctx, t, store, item, int64(100*(i+1)), int64(i+1))
		want = append(want, item.GetId())
	}

	var got []string

	request := &feesv1.ListBillLineItemsRequest{BillId: bill.GetId(), PageSize: 2}

	for {
		page, err := store.ListBillLineItems(ctx, request)
		if err != nil {
			t.Fatalf("ListBillLineItems: %v", err)
		}

		for _, item := range page.GetLineItems() {
			got = append(got, item.GetId())
		}

		if page.GetNextPageToken() == "" {
			break
		}

		request.PageToken = page.GetNextPageToken()
	}

	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("listed line items (-want +got):\n%s", diff)
	}
}

func TestStore_ListBillLineItemsOfAnEmptyOrMissingBill(t *testing.T) {
	t.Parallel()

	ctx, store := begin(t)
	bill := openBill(t, customer, december, usd)
	mustInsert(ctx, t, store, bill)

	empty, err := store.ListBillLineItems(ctx, &feesv1.ListBillLineItemsRequest{BillId: bill.GetId()})
	if err != nil || len(empty.GetLineItems()) != 0 {
		t.Errorf("ListBillLineItems of an empty bill = %d items, %v; want none", len(empty.GetLineItems()), err)
	}

	_, err = store.ListBillLineItems(ctx, &feesv1.ListBillLineItemsRequest{BillId: uuid.NewString()})
	if !errors.Is(err, repository.ErrNotFound) {
		t.Errorf("ListBillLineItems of a missing bill: error = %v, want %v", err, repository.ErrNotFound)
	}
}

// tamperedToken decodes a page token, applies change and encodes it again, keeping its filter digest valid.
func tamperedToken(t *testing.T, encoded string, change func(token *storagev1.PageToken)) string {
	t.Helper()

	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("decoding page token: %v", err)
	}

	var token storagev1.PageToken
	if err := proto.Unmarshal(raw, &token); err != nil {
		t.Fatalf("decoding page token: %v", err)
	}

	change(&token)

	raw, err = proto.Marshal(&token)
	if err != nil {
		t.Fatalf("encoding page token: %v", err)
	}

	return base64.RawURLEncoding.EncodeToString(raw)
}

// begin gives the test its own migrated database and a store on it.
func begin(t *testing.T) (context.Context, *repository.Store) {
	t.Helper()

	return encoretest.Begin(t), repository.New()
}

// openBill returns an open bill for one month from periodStart, with nothing on it yet.
func openBill(t *testing.T, customerID string, periodStart time.Time, currencyCode string) *feesv1.Bill {
	t.Helper()

	total, err := money.FromMinorUnits(0, currencyCode)
	if err != nil {
		t.Fatalf("FromMinorUnits: %v", err)
	}

	return &feesv1.Bill{
		Id:               uuid.NewString(),
		CustomerId:       customerID,
		CurrencyCode:     currencyCode,
		Status:           feesv1.BillStatus_BILL_STATUS_OPEN,
		PeriodStartAt:    timestamppb.New(periodStart),
		PeriodEndAt:      timestamppb.New(periodStart.AddDate(0, 1, 0)),
		CloseGracePeriod: durationpb.New(24 * time.Hour),
		Total:            total,
		CreatedAt:        timestamppb.New(periodStart),
	}
}

// closeBill returns bill as the workflow closes it, with the given total and count.
func closeBill(t *testing.T, bill *feesv1.Bill, totalMinor, lineItemCount int64) *feesv1.Bill {
	t.Helper()

	closed := proto.CloneOf(bill)
	closed.Status = feesv1.BillStatus_BILL_STATUS_CLOSED
	closed.CloseReason = feesv1.CloseReason_CLOSE_REASON_REQUESTED
	closed.ClosedAt = timestamppb.New(bill.GetPeriodEndAt().AsTime())
	closed.ChargeStatus = feesv1.ChargeStatus_CHARGE_STATUS_PENDING
	closed.LineItemCount = lineItemCount

	total, err := money.FromMinorUnits(totalMinor, bill.GetCurrencyCode())
	if err != nil {
		t.Fatalf("FromMinorUnits: %v", err)
	}

	closed.Total = total

	return closed
}

func lineItem(t *testing.T, bill *feesv1.Bill, key string, minorUnits int64) *feesv1.LineItem {
	t.Helper()

	return &feesv1.LineItem{
		Id:             uuid.Must(uuid.NewV7()).String(),
		BillId:         bill.GetId(),
		IdempotencyKey: key,
		Description:    "Fee " + key,
		Amount:         usdAmount(t, minorUnits),
		OriginalAmount: usdAmount(t, minorUnits),
		ExchangeRate:   "1",
		CreatedAt:      timestamppb.New(bill.GetPeriodStartAt().AsTime().Add(time.Hour)),
	}
}

func usdAmount(t *testing.T, minorUnits int64) *moneypb.Money {
	t.Helper()

	amount, err := money.FromMinorUnits(minorUnits, usd)
	if err != nil {
		t.Fatalf("FromMinorUnits: %v", err)
	}

	return amount
}

func mustInsert(ctx context.Context, t *testing.T, store *repository.Store, bill *feesv1.Bill) {
	t.Helper()

	if err := store.InsertBill(ctx, bill); err != nil {
		t.Fatalf("InsertBill: %v", err)
	}
}

func mustRecord(
	ctx context.Context, t *testing.T, store *repository.Store, item *feesv1.LineItem, totalMinor, count int64,
) {
	t.Helper()

	if err := store.RecordLineItem(ctx, item, usdAmount(t, totalMinor), count); err != nil {
		t.Fatalf("RecordLineItem: %v", err)
	}
}

func mustFinalise(ctx context.Context, t *testing.T, store *repository.Store, bill *feesv1.Bill, ids ...string) {
	t.Helper()

	if err := store.FinaliseBill(ctx, bill, ids); err != nil {
		t.Fatalf("FinaliseBill: %v", err)
	}
}

func assertStoredBill(ctx context.Context, t *testing.T, store *repository.Store, want *feesv1.Bill) {
	t.Helper()

	got, err := store.GetBill(ctx, want.GetId())
	if err != nil {
		t.Fatalf("GetBill: %v", err)
	}

	if diff := cmp.Diff(want, got, protocmp.Transform()); diff != "" {
		t.Errorf("stored bill (-want +got):\n%s", diff)
	}
}

func assertStoredLineItems(
	ctx context.Context, t *testing.T, store *repository.Store, billID string, want ...*feesv1.LineItem,
) {
	t.Helper()

	page, err := store.ListBillLineItems(ctx, &feesv1.ListBillLineItemsRequest{BillId: billID})
	if err != nil {
		t.Fatalf("ListBillLineItems: %v", err)
	}

	if diff := cmp.Diff(want, page.GetLineItems(), protocmp.Transform()); diff != "" {
		t.Errorf("stored line items (-want +got):\n%s", diff)
	}
}

// listAllBills follows next_page_token to the end and returns the IDs listed, in order.
func listAllBills(
	ctx context.Context, t *testing.T, store *repository.Store, request *feesv1.ListBillsRequest,
) []string {
	t.Helper()

	var ids []string

	for {
		page, err := store.ListBills(ctx, request)
		if err != nil {
			t.Fatalf("ListBills: %v", err)
		}

		for _, bill := range page.GetBills() {
			ids = append(ids, bill.GetId())
		}

		if page.GetNextPageToken() == "" {
			return ids
		}

		request.PageToken = page.GetNextPageToken()
	}
}

// storedEvents returns the bill's events in the order they were recorded.
func storedEvents(ctx context.Context, t *testing.T, billID string) []billEvent {
	t.Helper()

	rows, err := repository.DatabaseForTest().Query(ctx, `
		select event, status, coalesce(close_reason, ''), coalesce(charge_status, ''), total_minor, line_item_count,
			occurred_at
		from bills_events where bill_id = $1 order by id`, billID)
	if err != nil {
		t.Fatalf("querying bill events: %v", err)
	}
	defer rows.Close()

	var events []billEvent

	for rows.Next() {
		var event billEvent

		err := rows.Scan(&event.Event, &event.Status, &event.CloseReason, &event.ChargeStatus, &event.TotalMinor,
			&event.LineItemCount, &event.OccurredAt)
		if err != nil {
			t.Fatalf("scanning a bill event: %v", err)
		}

		event.OccurredAt = event.OccurredAt.UTC()
		events = append(events, event)
	}

	if err := rows.Err(); err != nil {
		t.Fatalf("reading bill events: %v", err)
	}

	return events
}
