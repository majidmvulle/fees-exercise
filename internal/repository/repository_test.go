package repository_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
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
	"github.com/majidmvulle/fees-exercise/internal/pagetoken"
	"github.com/majidmvulle/fees-exercise/internal/repository"
)

const (
	usd      = "USD"
	customer = "cust_1"
	// closedKey is how bills and bills_events store a closed bill's status and its closed event.
	closedKey = "closed"
	// openKey and requestedKey are an open bill's status and a requested close's reason, as stored.
	openKey      = "open"
	requestedKey = "requested"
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

func TestStore_StoreBillThenReadIt(t *testing.T) {
	t.Parallel()

	ctx, store := begin(t)
	bill := finishedBill(t, customer, december, usd, 635, 2)

	converted := lineItem(t, bill, "fee-1", 385)
	converted.OriginalAmount = &moneypb.Money{CurrencyCode: "OMR", Units: 1, Nanos: 481_000_000}
	converted.ExchangeRate = "2.6007999"
	converted.ExchangeRateAt = timestamppb.New(december.Add(-time.Hour))

	inBillCurrency := lineItem(t, bill, "fee-2", 250)

	mustStore(ctx, t, store, bill, converted, inBillCurrency)
	mustStore(ctx, t, store, bill, converted, inBillCurrency) // A retried store changes nothing.

	assertStoredBill(ctx, t, store, bill)
	assertStoredLineItems(ctx, t, store, bill.GetId(), converted, inBillCurrency)
}

func TestStore_GetBillReportsAMissingBill(t *testing.T) {
	t.Parallel()

	ctx, store := begin(t)

	if _, err := store.GetBill(ctx, uuid.NewString()); !errors.Is(err, repository.ErrNotFound) {
		t.Errorf("GetBill error = %v, want %v", err, repository.ErrNotFound)
	}
}

func TestStore_StoreBillRefusesAnUnfinishedBill(t *testing.T) {
	t.Parallel()

	ctx, store := begin(t)

	charging := finishedBill(t, customer, december, usd, 0, 0)
	charging.ChargeStatus = feesv1.ChargeStatus_CHARGE_STATUS_PENDING
	charging.ChargeCompletedAt = nil

	for name, bill := range map[string]*feesv1.Bill{
		openKey:    openBill(t, customer, december, usd),
		"charging": charging,
	} {
		if err := store.StoreBill(ctx, bill, nil); err == nil {
			t.Errorf("StoreBill of a bill that is %s succeeded, want it refused", name)
		}

		if _, err := store.GetBill(ctx, bill.GetId()); !errors.Is(err, repository.ErrNotFound) {
			t.Errorf("GetBill of the %s bill: error = %v, want %v", name, err, repository.ErrNotFound)
		}
	}
}

func TestStore_StoreBillWritesAllOrNothing(t *testing.T) {
	t.Parallel()

	ctx, store := begin(t)
	bill := finishedBill(t, customer, december, usd, 100, 1)

	// The schema refuses a line item with no amount, so the whole bill is refused with it.
	broken := lineItem(t, bill, "fee-2", 100)
	broken.Amount = usdAmount(t, 0)

	if err := store.StoreBill(ctx, bill, []*feesv1.LineItem{lineItem(t, bill, "fee-1", 100), broken}); err == nil {
		t.Fatal("StoreBill with an invalid line item succeeded")
	}

	if _, err := store.GetBill(ctx, bill.GetId()); !errors.Is(err, repository.ErrNotFound) {
		t.Errorf("GetBill after a failed store: error = %v, want %v", err, repository.ErrNotFound)
	}
}

func TestSchema_RefusesInconsistentBillStates(t *testing.T) {
	t.Parallel()

	// Each update is applied to a bill row that is open, or to a finished bill. The workflow stores only finished
	// bills, but the constraints refuse an inconsistent row whoever writes it.
	tests := []struct {
		name     string
		finished bool
		update   string
	}{
		{name: "unknown status", update: `status = 'archived'`},
		{name: "open with a close time", update: `closed_at = now()`},
		{name: "open with a close reason", update: `close_reason = 'requested'`},
		{name: "open with a charge", update: `charge_status = 'pending'`},
		{name: "closed without a reason", update: `status = 'closed', closed_at = now(), charge_status = 'pending'`},
		{name: "closed without a time", update: `status = 'closed', close_reason = 'requested', charge_status = 'pending'`},
		{name: "closed without a charge", update: `status = 'closed', close_reason = 'requested', closed_at = now()`},
		{name: "unknown close reason", finished: true, update: `close_reason = 'bored'`},
		{name: "unknown charge status", finished: true, update: `charge_status = 'refunded'`},
		{name: "outcome without a completion time", finished: true, update: `charge_completed_at = null`},
		{name: "completion time while pending", finished: true, update: `charge_status = 'pending'`},
		{name: "reopened", finished: true, update: `status = 'open'`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctx, store := begin(t)

			bill := finishedBill(t, customer, december, usd, 0, 0)
			if tt.finished {
				mustStore(ctx, t, store, bill)
			} else {
				insertOpenRow(ctx, t, bill.GetId())
			}

			_, err := repository.DatabaseForTest().Exec(ctx, `update bills set `+tt.update+` where id = $1`, bill.GetId())
			if err == nil {
				t.Errorf("update bills set %s: succeeded, want a check constraint to refuse it", tt.update)
			}
		})
	}
}

func TestStore_StoreBillRecordsTheLifecycleEvents(t *testing.T) {
	t.Parallel()

	ctx, store := begin(t)

	charged := finishedBill(t, customer, december, usd, 1500, 1)
	declined := finishedBill(t, customer, december, usd, 250, 1)
	declined.ChargeStatus = feesv1.ChargeStatus_CHARGE_STATUS_FAILED

	for _, bill := range []*feesv1.Bill{charged, charged, declined} {
		mustStore(ctx, t, store, bill, lineItem(t, bill, "fee-1", 1))
	}

	tests := []struct {
		bill        *feesv1.Bill
		chargeEvent string
		outcome     string
		total       int64
	}{
		{bill: charged, chargeEvent: "charge_succeeded", outcome: "succeeded", total: 1500},
		{bill: declined, chargeEvent: "charge_failed", outcome: "failed", total: 250},
	}

	for _, tt := range tests {
		want := []billEvent{
			{Event: "opened", Status: openKey, OccurredAt: tt.bill.GetCreatedAt().AsTime()},
			{
				Event: closedKey, Status: closedKey, CloseReason: requestedKey, ChargeStatus: "pending",
				TotalMinor: tt.total, LineItemCount: 1, OccurredAt: tt.bill.GetClosedAt().AsTime(),
			},
			{
				Event: tt.chargeEvent, Status: closedKey, CloseReason: requestedKey, ChargeStatus: tt.outcome,
				TotalMinor: tt.total, LineItemCount: 1, OccurredAt: tt.bill.GetChargeCompletedAt().AsTime(),
			},
		}

		if diff := cmp.Diff(want, storedEvents(ctx, t, tt.bill.GetId())); diff != "" {
			t.Errorf("%s bill events (-want +got):\n%s", tt.outcome, diff)
		}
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
			bill := finishedBill(t, customer, december, usd, 0, 0)
			mustStore(ctx, t, store, bill)

			if _, err := repository.DatabaseForTest().Exec(ctx, statement, bill.GetId()); err == nil {
				t.Errorf("%s: succeeded, want bills_events to refuse it", statement)
			}
		})
	}
}

func TestStore_ListBillsFiltersAndPages(t *testing.T) {
	t.Parallel()

	ctx, store := begin(t)

	var wantUSD []string // cust_1's USD bills, newest period first.

	for month := range 5 {
		bill := finishedBill(t, customer, december.AddDate(0, month, 0), usd, 0, 0)
		mustStore(ctx, t, store, bill)
		wantUSD = append([]string{bill.GetId()}, wantUSD...)
	}

	mustStore(ctx, t, store, finishedBill(t, customer, december, "GEL", 0, 0))
	mustStore(ctx, t, store, finishedBill(t, "cust_2", december, usd, 0, 0))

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

	openOnly, err := store.ListBills(ctx, &feesv1.ListBillsRequest{Status: feesv1.BillStatus_BILL_STATUS_OPEN})
	if err != nil || len(openOnly.GetBills()) != 0 {
		t.Errorf("ListBills of open bills = %d bills, %v; want none: open bills are not stored",
			len(openOnly.GetBills()), err)
	}

	// The token ListBills issues when the running bills are done starts the stored ones from the first.
	request = &feesv1.ListBillsRequest{CustomerId: customer, CurrencyCode: usd}
	request.PageToken = pagetoken.Encode(&storagev1.PageToken{FilterDigest: pagetoken.ForBills(request), Stored: true})

	if got := listAllBills(ctx, t, store, request); !cmp.Equal(wantUSD, got) {
		t.Errorf("listed from the start of the stored bills = %v, want %v", got, wantUSD)
	}
}

func TestStore_ListBillsPagesThroughBillsOfTheSamePeriod(t *testing.T) {
	t.Parallel()

	ctx, store := begin(t)

	// Every customer's bill for a month starts at the same instant, so pages split on the ID tie-break.
	const bills = 5

	want := make([]string, 0, bills)

	for i := range bills {
		bill := finishedBill(t, fmt.Sprintf("cust_%d", i), december, usd, 0, 0)
		mustStore(ctx, t, store, bill)
		want = append(want, bill.GetId())
	}

	slices.Sort(want)
	slices.Reverse(want)

	got := listAllBills(ctx, t, store, &feesv1.ListBillsRequest{PageSize: 2})
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("listed bills (-want +got):\n%s", diff)
	}
}

func TestStore_ListBillsRejectsBadPageTokens(t *testing.T) {
	t.Parallel()

	ctx, store := begin(t)

	for month := range 3 {
		mustStore(ctx, t, store, finishedBill(t, customer, december.AddDate(0, month, 0), usd, 0, 0))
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
		"two positions": {CustomerId: customer, PageToken: tampered(func(token *storagev1.PageToken) {
			token.Stored = true
		})},
		"continues the running bills": {CustomerId: customer, PageToken: tampered(func(token *storagev1.PageToken) {
			token.AfterTime, token.AfterId, token.RunningPageToken = nil, "", []byte("visibility")
		})},
	}

	for name, request := range tokens {
		if _, err := store.ListBills(ctx, request); !errors.Is(err, pagetoken.ErrInvalid) {
			t.Errorf("%s: error = %v, want %v", name, err, pagetoken.ErrInvalid)
		}
	}
}

func TestStore_ListBillLineItemsInTheOrderTheWorkflowAddedThem(t *testing.T) {
	t.Parallel()

	ctx, store := begin(t)
	bill := finishedBill(t, customer, december, usd, 200, 2)

	// The second item's ID is generated first, as on a worker whose clock runs behind, so ID order is wrong.
	second := lineItem(t, bill, "fee-2", 100)
	first := lineItem(t, bill, "fee-1", 100)
	second.CreatedAt = timestamppb.New(first.GetCreatedAt().AsTime().Add(time.Minute))

	mustStore(ctx, t, store, bill, first, second)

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
	bill := finishedBill(t, customer, december, usd, 500, 5)

	want := make([]string, 0, 5)
	items := make([]*feesv1.LineItem, 0, 5)

	for i := range 5 {
		item := lineItem(t, bill, fmt.Sprintf("fee-%d", i), 100)
		items = append(items, item)
		want = append(want, item.GetId())
	}

	mustStore(ctx, t, store, bill, items...)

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

func TestStore_GetLineItemByItsIdempotencyKey(t *testing.T) {
	t.Parallel()

	ctx, store := begin(t)
	bill := finishedBill(t, customer, december, usd, 300, 2)
	first := lineItem(t, bill, "fee-1", 100)
	second := lineItem(t, bill, "fee-2", 200)
	mustStore(ctx, t, store, bill, first, second)

	got, err := store.GetLineItem(ctx, bill.GetId(), "fee-2")
	if err != nil {
		t.Fatalf("GetLineItem: %v", err)
	}

	if diff := cmp.Diff(second, got, protocmp.Transform()); diff != "" {
		t.Errorf("GetLineItem (-want +got):\n%s", diff)
	}

	missing := map[string]struct{ billID, key string }{
		"unknown key":  {bill.GetId(), "fee-3"},
		"unknown bill": {uuid.NewString(), "fee-1"},
	}

	for name, lookup := range missing {
		if _, err := store.GetLineItem(ctx, lookup.billID, lookup.key); !errors.Is(err, repository.ErrNotFound) {
			t.Errorf("%s: error = %v, want %v", name, err, repository.ErrNotFound)
		}
	}
}

func TestStore_ListBillLineItemsOfAnEmptyOrMissingBill(t *testing.T) {
	t.Parallel()

	ctx, store := begin(t)
	bill := finishedBill(t, customer, december, usd, 0, 0)
	mustStore(ctx, t, store, bill)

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

// finishedBill returns a bill for one month from periodStart as its workflow stores it: closed at the end of the
// period, charged a minute later, with the given total and count.
func finishedBill(
	t *testing.T, customerID string, periodStart time.Time, currencyCode string, totalMinor, lineItemCount int64,
) *feesv1.Bill {
	t.Helper()

	bill := openBill(t, customerID, periodStart, currencyCode)
	bill.Status = feesv1.BillStatus_BILL_STATUS_CLOSED
	bill.CloseReason = feesv1.CloseReason_CLOSE_REASON_REQUESTED
	bill.ClosedAt = timestamppb.New(bill.GetPeriodEndAt().AsTime())
	bill.ChargeStatus = feesv1.ChargeStatus_CHARGE_STATUS_SUCCEEDED
	bill.ChargeCompletedAt = timestamppb.New(bill.GetPeriodEndAt().AsTime().Add(time.Minute))
	bill.LineItemCount = lineItemCount

	total, err := money.FromMinorUnits(totalMinor, currencyCode)
	if err != nil {
		t.Fatalf("FromMinorUnits: %v", err)
	}

	bill.Total = total

	return bill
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

func mustStore(
	ctx context.Context, t *testing.T, store *repository.Store, bill *feesv1.Bill, lineItems ...*feesv1.LineItem,
) {
	t.Helper()

	if err := store.StoreBill(ctx, bill, lineItems); err != nil {
		t.Fatalf("StoreBill: %v", err)
	}
}

// insertOpenRow writes an open bill row directly, as no code path stores one any more.
func insertOpenRow(ctx context.Context, t *testing.T, billID string) {
	t.Helper()

	_, err := repository.DatabaseForTest().Exec(ctx, `
		insert into bills (id, customer_id, currency_code, status, period_start_at, period_end_at,
			close_grace_period_ns, created_at)
		values ($1, $2, $3, 'open', $4, $5, 0, $4)`,
		billID, customer, usd, december, december.AddDate(0, 1, 0))
	if err != nil {
		t.Fatalf("inserting an open bill row: %v", err)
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
