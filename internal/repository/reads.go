package repository

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
	"sdk.encore.dev/v2/storage/postgres"

	storagev1 "github.com/majidmvulle/fees-exercise/gen/go/fees/storage/v1"
	feesv1 "github.com/majidmvulle/fees-exercise/gen/go/fees/v1"
	"github.com/majidmvulle/fees-exercise/internal/money"
	"github.com/majidmvulle/fees-exercise/internal/pagetoken"
)

const (
	defaultPageSize = 50

	billColumns = `id, customer_id, currency_code, status, period_start_at, period_end_at, close_grace_period_ns,
		total_minor, line_item_count, close_reason, created_at, closed_at, charge_status, charge_completed_at`
	lineItemColumns = `id, bill_id, idempotency_key, description, amount_minor, currency_code, created_at,
		original_amount_minor, original_currency_code, exchange_rate::text, exchange_rate_at`
)

// scanner is a row ready to be scanned: a *postgres.Row, or *postgres.Rows positioned on a row.
type scanner interface {
	Scan(dest ...any) error
}

// whereClause builds a WHERE clause from conditions joined by AND, numbering their parameters in order.
type whereClause struct {
	conditions []string
	args       []any
}

// GetBill returns a bill, or ErrNotFound.
func (s *Store) GetBill(ctx context.Context, billID string) (*feesv1.Bill, error) {
	bill, err := scanBill(s.read.QueryRow(ctx, `select `+billColumns+` from bills where id = $1`, billID))
	if err != nil {
		return nil, fmt.Errorf("getting bill %s: %w", billID, err)
	}

	return bill, nil
}

// ListBills returns one page of stored bills, newest period first, matching the request's filters. Its page token is
// one this method issued, or one that starts the stored part of a listing.
func (s *Store) ListBills(ctx context.Context, request *feesv1.ListBillsRequest) (*feesv1.ListBillsResponse, error) {
	status, err := enumKey(request.GetStatus())
	if err != nil {
		return nil, err
	}

	filters := pagetoken.ForBills(request)

	after, err := decodeStoredPageToken(request.GetPageToken(), filters)
	if err != nil {
		return nil, err
	}

	var query whereClause

	query.addIf(request.GetCustomerId() != "", "customer_id = ", request.GetCustomerId())
	query.addIf(status != nil, "status = ", deref(status))
	query.addIf(request.GetCurrencyCode() != "", "currency_code = ", request.GetCurrencyCode())

	if after != nil {
		query.addKeyset("(period_start_at, id) < ", after.GetAfterTime().AsTime(), after.GetAfterId())
	}

	pageSize := pageSizeOrDefault(request.GetPageSize())
	sql := `select ` + billColumns + ` from bills` + query.String() +
		` order by period_start_at desc, id desc limit ` + strconv.Itoa(pageSize+1)

	bills, err := queryAll(ctx, s.read, sql, query.args, scanBill)
	if err != nil {
		return nil, fmt.Errorf("listing bills: %w", err)
	}

	response := &feesv1.ListBillsResponse{Bills: bills}
	if len(bills) > pageSize {
		last := bills[pageSize-1]
		response.Bills = bills[:pageSize]
		response.NextPageToken = pagetoken.Encode(pagetoken.After(filters, last.GetPeriodStartAt(), last.GetId()))
	}

	return response, nil
}

// GetLineItem returns the stored line item a bill holds under an idempotency key, or ErrNotFound if the bill is not
// stored or holds no such line item.
func (s *Store) GetLineItem(ctx context.Context, billID, idempotencyKey string) (*feesv1.LineItem, error) {
	row := s.read.QueryRow(ctx, `select `+lineItemColumns+` from bills_line_items
		where bill_id = $1 and idempotency_key = $2`, billID, idempotencyKey)

	item, err := scanLineItem(row)
	if errors.Is(err, postgres.ErrNoRows) {
		return nil, fmt.Errorf("line item %q of bill %s: %w", idempotencyKey, billID, ErrNotFound)
	}

	if err != nil {
		return nil, fmt.Errorf("getting line item %q of bill %s: %w", idempotencyKey, billID, err)
	}

	return item, nil
}

// ListBillLineItems returns one page of a stored bill's line items in the order they were added, or ErrNotFound if
// the bill is not stored. They are ordered by created_at, the workflow's clock when each was added, which never goes
// back within a bill; the ID only breaks ties. The ID alone would follow the worker's clock, which can.
func (s *Store) ListBillLineItems(
	ctx context.Context, request *feesv1.ListBillLineItemsRequest,
) (*feesv1.ListBillLineItemsResponse, error) {
	filters := pagetoken.ForLineItems(request.GetBillId())

	after, err := decodeStoredPageToken(request.GetPageToken(), filters)
	if err != nil {
		return nil, err
	}

	var query whereClause

	query.addIf(true, "bill_id = ", request.GetBillId())

	if after != nil {
		query.addKeyset("(created_at, id) > ", after.GetAfterTime().AsTime(), after.GetAfterId())
	}

	pageSize := pageSizeOrDefault(request.GetPageSize())
	sql := `select ` + lineItemColumns + ` from bills_line_items` + query.String() +
		` order by created_at, id limit ` + strconv.Itoa(pageSize+1)

	items, err := queryAll(ctx, s.read, sql, query.args, scanLineItem)
	if err != nil {
		return nil, fmt.Errorf("listing line items of bill %s: %w", request.GetBillId(), err)
	}

	if len(items) == 0 {
		if err := s.checkBillExists(ctx, request.GetBillId()); err != nil {
			return nil, err
		}
	}

	response := &feesv1.ListBillLineItemsResponse{LineItems: items}
	if len(items) > pageSize {
		response.LineItems = items[:pageSize]
		last := items[pageSize-1]
		response.NextPageToken = pagetoken.Encode(pagetoken.After(filters, last.GetCreatedAt(), last.GetId()))
	}

	return response, nil
}

// decodeStoredPageToken returns the position a page token continues from, or nil to start from the first row. A token
// for the running part of a bill listing can't continue here, and is ErrInvalid.
func decodeStoredPageToken(encoded string, filters []byte) (*storagev1.PageToken, error) {
	token, err := pagetoken.Decode(encoded, filters)
	if err != nil {
		return nil, fmt.Errorf("decoding the page token: %w", err)
	}

	if len(token.GetRunningPageToken()) > 0 {
		return nil, fmt.Errorf("%w: it continues the running bills, not the stored ones", pagetoken.ErrInvalid)
	}

	if !pagetoken.HasPosition(token) {
		return nil, nil //nolint:nilnil // No position means the first row, which is not an error.
	}

	return token, nil
}

// checkBillExists returns ErrNotFound unless the bill is stored.
func (s *Store) checkBillExists(ctx context.Context, billID string) error {
	var exists bool
	if err := s.read.QueryRow(ctx, `select exists (select 1 from bills where id = $1)`, billID).Scan(&exists); err != nil {
		return fmt.Errorf("checking bill %s exists: %w", billID, err)
	}

	if !exists {
		return fmt.Errorf("bill %s: %w", billID, ErrNotFound)
	}

	return nil
}

// addIf adds the condition "<prefix>$n" with arg when include is true.
func (w *whereClause) addIf(include bool, prefix string, arg any) {
	if include {
		w.args = append(w.args, arg)
		w.conditions = append(w.conditions, prefix+"$"+strconv.Itoa(len(w.args)))
	}
}

// addKeyset adds the row comparison "<prefix>($n, $n+1)".
func (w *whereClause) addKeyset(prefix string, first, second any) {
	w.args = append(w.args, first, second)
	n := len(w.args)
	w.conditions = append(w.conditions, fmt.Sprintf("%s($%d, $%d)", prefix, n-1, n))
}

// String returns the clause with a leading space, or "" when there are no conditions.
func (w *whereClause) String() string {
	if len(w.conditions) == 0 {
		return ""
	}

	return " where " + strings.Join(w.conditions, " and ")
}

// queryAll runs a query and scans every row with scan.
func queryAll[T any](
	ctx context.Context, ref postgres.DatabaseRef, sql string, args []any, scan func(scanner) (T, error),
) ([]T, error) {
	rows, err := ref.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("querying: %w", err)
	}
	defer rows.Close()

	var results []T

	for rows.Next() {
		result, err := scan(rows)
		if err != nil {
			return nil, err
		}

		results = append(results, result)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading rows: %w", err)
	}

	return results, nil
}

// scanBill scans a row of billColumns into a bill.
func scanBill(row scanner) (*feesv1.Bill, error) {
	var (
		bill                                  feesv1.Bill
		status, closeReason, chargeStatus     *string
		periodStart, periodEnd, createdAt     time.Time
		closedAt, chargeCompletedAt           *time.Time
		graceNanos, totalMinor, lineItemCount int64
	)

	err := row.Scan(&bill.Id, &bill.CustomerId, &bill.CurrencyCode, &status, &periodStart, &periodEnd, &graceNanos,
		&totalMinor, &lineItemCount, &closeReason, &createdAt, &closedAt, &chargeStatus, &chargeCompletedAt)
	if errors.Is(err, postgres.ErrNoRows) {
		return nil, ErrNotFound
	}

	if err != nil {
		return nil, fmt.Errorf("scanning bill: %w", err)
	}

	if err := scanBillEnums(&bill, status, closeReason, chargeStatus); err != nil {
		return nil, err
	}

	total, err := money.FromMinorUnits(totalMinor, bill.GetCurrencyCode())
	if err != nil {
		return nil, fmt.Errorf("bill %s total: %w", bill.GetId(), err)
	}

	bill.PeriodStartAt = timestamppb.New(periodStart)
	bill.PeriodEndAt = timestamppb.New(periodEnd)
	bill.CloseGracePeriod = durationpb.New(time.Duration(graceNanos))
	bill.Total = total
	bill.LineItemCount = lineItemCount
	bill.CreatedAt = timestamppb.New(createdAt)
	bill.ClosedAt = optionalTimestamp(closedAt)
	bill.ChargeCompletedAt = optionalTimestamp(chargeCompletedAt)

	return &bill, nil
}

// scanBillEnums sets the bill's enum fields from their stored keys.
func scanBillEnums(bill *feesv1.Bill, status, closeReason, chargeStatus *string) error {
	var err error

	if bill.Status, err = enumFromKey[feesv1.BillStatus](status); err != nil {
		return fmt.Errorf("bill %s: %w", bill.GetId(), err)
	}

	if bill.CloseReason, err = enumFromKey[feesv1.CloseReason](closeReason); err != nil {
		return fmt.Errorf("bill %s: %w", bill.GetId(), err)
	}

	if bill.ChargeStatus, err = enumFromKey[feesv1.ChargeStatus](chargeStatus); err != nil {
		return fmt.Errorf("bill %s: %w", bill.GetId(), err)
	}

	return nil
}

// scanLineItem scans a row of lineItemColumns into a line item.
func scanLineItem(row scanner) (*feesv1.LineItem, error) {
	var (
		item                 feesv1.LineItem
		amountMinor          int64
		currencyCode         string
		createdAt            time.Time
		originalMinor        int64
		originalCurrencyCode string
		exchangeRateAt       *time.Time
	)

	err := row.Scan(&item.Id, &item.BillId, &item.IdempotencyKey, &item.Description, &amountMinor, &currencyCode,
		&createdAt, &originalMinor, &originalCurrencyCode, &item.ExchangeRate, &exchangeRateAt)
	if err != nil {
		return nil, fmt.Errorf("scanning line item: %w", err)
	}

	amount, err := money.FromMinorUnits(amountMinor, currencyCode)
	if err != nil {
		return nil, fmt.Errorf("line item %s amount: %w", item.GetId(), err)
	}

	original, err := money.FromMinorUnits(originalMinor, originalCurrencyCode)
	if err != nil {
		return nil, fmt.Errorf("line item %s original amount: %w", item.GetId(), err)
	}

	item.Amount = amount
	item.OriginalAmount = original
	item.ExchangeRateAt = optionalTimestamp(exchangeRateAt)
	item.CreatedAt = timestamppb.New(createdAt)

	return &item, nil
}

// pageSizeOrDefault returns the requested page size, or the default when none was given.
func pageSizeOrDefault(requested int32) int {
	if requested <= 0 {
		return defaultPageSize
	}

	return int(requested)
}

// optionalTimestamp returns a nullable column value as a timestamp, nil for NULL.
func optionalTimestamp(t *time.Time) *timestamppb.Timestamp {
	if t == nil {
		return nil
	}

	return timestamppb.New(*t)
}

// deref returns the string s points to, or "" for nil.
func deref(s *string) string {
	if s == nil {
		return ""
	}

	return *s
}
