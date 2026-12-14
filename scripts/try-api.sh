#!/usr/bin/env bash
# Exercises the Fees API end to end against a running local stack: `make temporal` in one terminal, `make run` in
# another. Needs curl and jq; the last part also needs the Temporal CLI.
#
#   scripts/try-api.sh                 # everything
#   scripts/try-api.sh --no-temporal   # skip closing bills through Temporal
#   FEES_API=http://localhost:4000 scripts/try-api.sh
#
# The API refuses to close a bill before its month ends, so the closing part signals the workflow directly with the
# Temporal CLI, as an operator would. Each run uses new customer IDs, so it can be repeated.

set -uo pipefail

BASE=${FEES_API:-http://api.localhost:4000}
USE_TEMPORAL=1
[[ ${1-} == --no-temporal ]] && USE_TEMPORAL=0

for tool in curl jq; do
	command -v "$tool" >/dev/null || { echo "needs $tool" >&2; exit 2; }
done

TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

RUN=$(date -u +%s)
CUSTOMER="try-${RUN}"
DECLINED="decline_try-${RUN}"
MONTH=$(date -u +%Y-%m)
year=${MONTH%-*} month=$((10#${MONTH#*-}))
if ((month == 12)); then NEXT_MONTH="$((year + 1))-01"; else NEXT_MONTH=$(printf '%s-%02d' "$year" $((month + 1))); fi

PASSED=0 FAILED=0 SKIPPED=0
STATUS="" BODY=""

green() { printf '\033[32m%s\033[0m' "$1"; }
red() { printf '\033[31m%s\033[0m' "$1"; }
yellow() { printf '\033[33m%s\033[0m' "$1"; }
section() { printf '\n== %s\n' "$1"; }
pass() { PASSED=$((PASSED + 1)); echo "  $(green PASS) $1"; }
fail() { FAILED=$((FAILED + 1)); echo "  $(red FAIL) $1"; echo "       $2"; }
skip() { SKIPPED=$((SKIPPED + 1)); echo "  $(yellow SKIP) $1: $2"; }

# call METHOD PATH [BODY] [curl args...]: sends a request; sets STATUS and BODY, and keeps the headers in $TMP/headers.
call() {
	local method=$1 path=$2 body=${3-}
	shift $(($# < 3 ? $# : 3))

	local args=(-sS -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' -X "$method" "$BASE$path")
	[[ -n $body ]] && args+=(-H 'Content-Type: application/json' --data-binary "$body")

	STATUS=$(curl "${args[@]}" "$@" 2>"$TMP/curl_error") || STATUS="000"
	BODY=$(cat "$TMP/body" 2>/dev/null)
	if [[ $STATUS == 000 ]]; then BODY=$(cat "$TMP/curl_error"); fi
}

reason() { jq -r '[.details[]?.reason // empty][0] // ""' <<<"$BODY" 2>/dev/null; }
field() { jq -r "$1" <<<"$BODY" 2>/dev/null; }
header() { grep -i "^$1:" "$TMP/headers" | head -1 | cut -d' ' -f2- | tr -d '\r'; }

# expect NAME STATUS [REASON]: checks the last response's status and, when given, its ErrorInfo reason.
expect() {
	local name=$1 want=$2 want_reason=${3-} got_reason
	got_reason=$(reason)

	if [[ $STATUS == "$want" && (-z $want_reason || $got_reason == "$want_reason") ]]; then
		pass "$name"
	else
		fail "$name" "want $want ${want_reason}, got $STATUS ${got_reason}: $(head -c 300 <<<"$BODY")"
	fi
}

# check NAME JQ: passes when the jq expression is true of the last response's body.
check() {
	if jq -e "$2" <<<"$BODY" >/dev/null 2>&1; then pass "$1"; else fail "$1" "$2 is not true of: $(head -c 300 <<<"$BODY")"; fi
}

# fee KEY DESCRIPTION CURRENCY UNITS [NANOS]: a line item request body.
fee() {
	jq -nc --arg key "$1" --arg description "$2" --arg currency "$3" --arg units "$4" --argjson nanos "${5:-0}" \
		'{idempotencyKey: $key, description: $description, amount: {currencyCode: $currency, units: $units, nanos: $nanos}}'
}

# money_sum: the sum of the line items' amounts in nanos, from a ListBillLineItems body.
money_sum() { jq '[.lineItems[].amount | (.units | tonumber) * 1000000000 + (.nanos // 0)] | add // 0' <<<"$BODY"; }
# money_nanos: a Money value in nanos, from the jq path given.
money_nanos() { jq "$1 | (.units // \"0\" | tonumber) * 1000000000 + (.nanos // 0)" <<<"$BODY"; }

# wait_for_charge BILL_ID: polls GetBill until the bill is closed and its charge has an outcome, for up to a minute.
wait_for_charge() {
	for _ in $(seq 60); do
		call GET "/v1/bills/$1"
		if [[ $STATUS == 200 && $(field .bill.status) == BILL_STATUS_CLOSED &&
			$(field .bill.chargeStatus) != CHARGE_STATUS_PENDING ]]; then
			return 0
		fi
		sleep 1
	done
	return 1
}

echo "Fees API at $BASE; customer $CUSTOMER; month $MONTH"

section "Reachable"
call GET "/v1/bills?pageSize=1"
if [[ $STATUS != 200 ]]; then
	fail "ListBills answers" "got $STATUS: $BODY"
	echo "Start the stack first: 'make temporal' in one terminal, 'make run' in another." >&2
	exit 1
fi
pass "ListBills answers"

section "CreateBill"
call POST "/v1/customers/$CUSTOMER/bills" "{\"currencyCode\":\"USD\",\"billingMonth\":\"$MONTH\"}"
expect "creates this month's USD bill" 201
BILL=$(field .bill.id)
check "the new bill is open, in USD, with a zero total" \
	'.bill.status == "BILL_STATUS_OPEN" and .bill.currencyCode == "USD" and ((.bill.total.units // "0") == "0")'
if [[ $(header location) == "/v1/bills/$BILL" ]]; then pass "Location names the bill"; else
	fail "Location names the bill" "got '$(header location)'"; fi

call POST "/v1/customers/$CUSTOMER/bills" "{\"currencyCode\":\"USD\",\"billingMonth\":\"$MONTH\"}"
expect "a repeat answers 200" 200
check "a repeat returns the same bill" ".bill.id == \"$BILL\""

call POST "/v1/customers/$CUSTOMER/bills" "{\"currencyCode\":\"GEL\",\"billingMonth\":\"$MONTH\"}"
expect "the same month in another currency is refused" 409 BILL_EXISTS

call POST "/v1/customers/$CUSTOMER/bills" "{\"currencyCode\":\"EUR\",\"billingMonth\":\"$MONTH\"}"
expect "an unsupported currency is refused" 400
call POST "/v1/customers/$CUSTOMER/bills" '{"currencyCode":"USD","billingMonth":"2026-13"}'
expect "month 13 is refused" 400
call POST "/v1/customers/$CUSTOMER/bills" '{"currencyCode":"USD","billingMonth":"2020-01"}'
expect "a month whose end plus grace has passed is refused" 400 INVALID_PERIOD
call POST "/v1/customers/$CUSTOMER/bills" '{"currencyCode":"USD","billingMonth":"2026-12","closeGracePeriod":"604801s"}'
expect "a grace period over 7 days is refused" 400

call POST "/v1/customers/$CUSTOMER/bills" "{\"currencyCode\":\"USD\",\"billingMonth\":\"$NEXT_MONTH\"}"
expect "next month's bill can be opened" 201
NEXT_BILL=$(field .bill.id)

section "GetBill and GetCurrentBill"
call GET "/v1/bills/$BILL"
expect "GetBill reads the open bill" 200
call GET "/v1/bills/00000000-0000-4000-8000-000000000000"
expect "an unknown bill is not found" 404 BILL_NOT_FOUND
call GET "/v1/bills/not-a-uuid"
expect "a bill ID that isn't a UUID is refused" 400
call GET "/v1/customers/$CUSTOMER/bills:current"
expect "GetCurrentBill answers" 200
check "the current bill is this month's" ".bill.id == \"$BILL\""
call GET "/v1/customers/nobody-$RUN/bills:current"
expect "a customer with no bill has no current bill" 404 BILL_NOT_FOUND

section "AddLineItem"
call POST "/v1/bills/$BILL/line-items" '{"description":"International wire fee","amount":{"currencyCode":"USD","units":"12","nanos":500000000}}' \
	-H "Idempotency-Key: wire-$RUN"
expect "a fee with its key in the Idempotency-Key header" 200
WIRE_ID=$(field .lineItem.id)
check "the bill's total is 12.50" '.bill.total.units == "12" and .bill.total.nanos == 500000000'

call POST "/v1/bills/$BILL/line-items" '{"description":"International wire fee","amount":{"currencyCode":"USD","units":"12","nanos":500000000}}' \
	-H "Idempotency-Key: wire-$RUN"
expect "a retry answers 200" 200
check "a retry returns the original line item and adds nothing" \
	".lineItem.id == \"$WIRE_ID\" and .bill.total.units == \"12\" and .bill.total.nanos == 500000000"

call POST "/v1/bills/$BILL/line-items" "$(fee "wire-$RUN" "International wire fee" USD 13)"
expect "the same key for a different amount is refused" 409 IDEMPOTENCY_KEY_REUSED
call POST "/v1/bills/$BILL/line-items" "$(fee "other-$RUN" "Wire fee" USD 1)" -H "Idempotency-Key: wire-$RUN"
expect "a header key that differs from the body's is refused" 400 IDEMPOTENCY_KEY_MISMATCH

call POST "/v1/bills/$BILL/line-items" "$(fee "statement-$RUN" "Paper statement" USD 3)"
expect "a fee with its key in the body" 200

call POST "/v1/bills/$BILL/line-items" "$(fee "zero-$RUN" "Nothing" USD 0)"
expect "a zero amount is refused" 400
call POST "/v1/bills/$BILL/line-items" "$(fee "negative-$RUN" "Refund" USD -1)"
expect "a negative amount is refused" 400
call POST "/v1/bills/$BILL/line-items" "$(fee "subcent-$RUN" "Half a cent" USD 0 5000000)"
expect "an amount finer than a cent is refused" 400 INVALID_LINE_ITEM
call POST "/v1/bills/$BILL/line-items" "$(fee "eur-$RUN" "Euro fee" EUR 1)"
expect "a fee in an unsupported currency is refused" 400
call POST "/v1/bills/$BILL/line-items" "$(fee "ctrl-$RUN" $'Two\nlines' USD 1)"
expect "a description with a control character is refused" 400
call POST "/v1/bills/$BILL/line-items" '{"description":"No key","amount":{"currencyCode":"USD","units":"1"}}'
expect "a fee without an idempotency key is refused" 400
call POST "/v1/bills/$NEXT_BILL/line-items" "$(fee "early-$RUN" "Too early" USD 1)"
expect "a fee for a month that hasn't started is refused" 400 PERIOD_NOT_STARTED

call POST "/v1/bills/$BILL/line-items" "$(fee "fx-$RUN" "Card FX fee" GEL 10)"
if [[ $STATUS == 503 && $(reason) == EXCHANGE_RATE_UNAVAILABLE ]]; then
	skip "a GEL fee is converted to USD" "no exchange rate could be fetched (network?)"
else
	expect "a GEL fee is converted to USD" 200
	check "the line item keeps both amounts and the rate" \
		'.lineItem.amount.currencyCode == "USD" and .lineItem.originalAmount.currencyCode == "GEL" and (.lineItem.exchangeRate | length > 0)'

	call POST "/v1/bills/$BILL/line-items" "$(fee "fx-tiny-$RUN" "Tiny FX fee" GEL 0 10000000)"
	expect "a GEL fee worth less than a cent is refused" 400 INVALID_LINE_ITEM
fi

section "ListBillLineItems"
call GET "/v1/bills/$BILL/line-items"
expect "lists the line items" 200
ITEMS=$(field '.lineItems | length')
LINE_SUM=$(money_sum)
call GET "/v1/bills/$BILL"
if [[ $(money_nanos .bill.total) == "$LINE_SUM" ]]; then pass "the bill's total is the sum of its $ITEMS line items"; else
	fail "the bill's total is the sum of its line items" "total $(money_nanos .bill.total) nanos, items $LINE_SUM nanos"; fi

call GET "/v1/bills/$BILL/line-items?pageSize=1"
expect "the first page of one" 200
FIRST=$(field '.lineItems[0].id')
TOKEN=$(field '.nextPageToken')
if [[ -n $TOKEN ]]; then
	call GET "/v1/bills/$BILL/line-items?pageSize=1&pageToken=$(jq -rn --arg t "$TOKEN" '$t | @uri')"
	expect "the next page" 200
	check "the next page holds the next line item" ".lineItems[0].id != \"$FIRST\""
else
	fail "a page of one has a next page token" "nextPageToken is empty"
fi
call GET "/v1/bills/$BILL/line-items?pageToken=bogus"
expect "a made-up page token is refused" 400 INVALID_PAGE_TOKEN

section "ListBills"
call GET "/v1/customers/$CUSTOMER/bills?status=BILL_STATUS_OPEN"
expect "lists the customer's open bills" 200
check "both of the customer's bills are listed" "[.bills[].id] | (index(\"$BILL\") != null and index(\"$NEXT_BILL\") != null)"
call GET "/v1/bills?status=BILL_STATUS_OPEN&currency_code=USD&pageSize=5"
expect "lists open USD bills across customers" 200
check "every bill listed is open and in USD" 'all(.bills[]; .status == "BILL_STATUS_OPEN" and .currencyCode == "USD")'
call GET "/v1/bills?pageSize=201"
expect "a page size over 200 is refused" 400

section "CloseBill"
call POST "/v1/bills/$BILL:close" '{}'
expect "closing before the month ends is refused" 400 PERIOD_NOT_ENDED
call POST "/v1/bills/00000000-0000-4000-8000-000000000000:close" '{}'
expect "closing an unknown bill is not found" 404 BILL_NOT_FOUND

section "Connect"
call POST "/fees.v1.BillService/GetBill" "{\"billId\":\"$BILL\"}"
expect "GetBill over Connect with JSON" 200
check "Connect returns the same bill" ".bill.id == \"$BILL\""

section "Closing and charging, through Temporal"
if ((USE_TEMPORAL == 0)); then
	skip "closing through Temporal" "--no-temporal"
elif ! command -v temporal >/dev/null; then
	skip "closing through Temporal" "the temporal CLI isn't installed"
else
	call GET "/v1/bills/$BILL"
	TOTAL_BEFORE=$(money_nanos .bill.total)

	if temporal workflow signal --workflow-id "bill-$BILL" --name Close >/dev/null 2>"$TMP/signal_error"; then
		pass "the Close signal is delivered"
	else
		fail "the Close signal is delivered" "$(cat "$TMP/signal_error")"
	fi

	if wait_for_charge "$BILL"; then
		pass "the bill closes and its charge gets an outcome"
		check "closed on request and charged" \
			'.bill.closeReason == "CLOSE_REASON_REQUESTED" and .bill.chargeStatus == "CHARGE_STATUS_SUCCEEDED"'
		if [[ $(money_nanos .bill.total) == "$TOTAL_BEFORE" ]]; then pass "the total is unchanged by closing"; else
			fail "the total is unchanged by closing" "before $TOTAL_BEFORE, after $(money_nanos .bill.total)"; fi
	else
		fail "the bill closes and its charge gets an outcome" "still $(field .bill.status) $(field .bill.chargeStatus)"
	fi

	call POST "/v1/bills/$BILL/line-items" "$(fee "late-$RUN" "Too late" USD 1)"
	expect "a new fee for the closed bill is refused" 400 BILL_CLOSED
	call POST "/v1/bills/$BILL/line-items" '{"description":"International wire fee","amount":{"currencyCode":"USD","units":"12","nanos":500000000}}' \
		-H "Idempotency-Key: wire-$RUN"
	expect "a retry of a billed fee still answers 200" 200
	check "the retry returns the billed line item" ".lineItem.id == \"$WIRE_ID\""

	call POST "/v1/bills/$BILL:close" '{}'
	expect "closing a closed bill succeeds" 202
	if [[ $(header location) == "/v1/bills/$BILL" ]]; then pass "the 202 carries the bill's Location"; else
		fail "the 202 carries the bill's Location" "got '$(header location)'"; fi

	# Listing reads Temporal's visibility store until the bill is stored, and visibility lags by about a second.
	for _ in $(seq 10); do
		call GET "/v1/customers/$CUSTOMER/bills?status=BILL_STATUS_CLOSED"
		jq -e "[.bills[].id] | index(\"$BILL\") != null" <<<"$BODY" >/dev/null 2>&1 && break
		sleep 1
	done
	expect "lists the customer's closed bills" 200
	check "the closed bill is listed" "[.bills[].id] | index(\"$BILL\") != null"

	call POST "/v1/customers/$DECLINED/bills" "{\"currencyCode\":\"USD\",\"billingMonth\":\"$MONTH\"}"
	DECLINED_BILL=$(field .bill.id)
	call POST "/v1/bills/$DECLINED_BILL/line-items" "$(fee "declined-$RUN" "Wire fee" USD 5)"
	temporal workflow signal --workflow-id "bill-$DECLINED_BILL" --name Close >/dev/null 2>&1
	if wait_for_charge "$DECLINED_BILL"; then
		check "a declined charge leaves the bill closed and FAILED" \
			'.bill.status == "BILL_STATUS_CLOSED" and .bill.chargeStatus == "CHARGE_STATUS_FAILED"'
	else
		fail "a declined charge gets an outcome" "still $(field .bill.status) $(field .bill.chargeStatus)"
	fi

	# Leave next month's bill open: its timer closes it after that month ends, or close it the same way.
fi

printf '\n%s passed, %s failed, %s skipped\n' "$(green "$PASSED")" "$(red "$FAILED")" "$(yellow "$SKIPPED")"
((FAILED == 0))
