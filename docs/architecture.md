# Fees API: Architecture and Plan

Written as the plan before the code and kept in step with it. Sections marked **Decided** were agreed during planning
and are built as described.

## 1. Problem

A Fees API that opens one bill per customer per calendar month, accrues line items progressively, closes the bill at
period end, and exposes the final invoice (total and line items). Temporal is the first-class store of bill state; one
bill is one workflow.

Requirements from the exercise brief:

1. Create a bill at the start of a period.
2. Add line items to an open bill.
3. Close an active bill, showing the total and every line item charged.
4. Reject line items once the bill is closed.
5. Query open and closed bills.
6. Multi-currency: GEL and USD (we add OMR, which has 3 decimal places).
7. Encore, Temporal (local dev server), Temporal signals, README, unit tests.

## 2. Stack (Decided)

| Concern | Choice | Why |
| --- | --- | --- |
| Language | Go 1.27 | Required. |
| Platform | Encore **v2** (`sdk.encore.dev/v2`) | Current Encore release. Native gRPC spec and declared `workers` for the Temporal worker. The brief links v1 docs; the README explains the choice. |
| Contract | Protobuf + buf + protovalidate | One contract for every transport; requests are validated at the edge. |
| Transport | connect-go **v2** | One server answers gRPC, gRPC-Web and Connect. v2 because Vanguard, health, reflection and validation all moved to it. |
| REST | Vanguard v0.6, driven by `google.api.http` annotations | Answers the brief's "RESTful" ask without a second contract. Vanguard answers every success with 200; a small middleware gives a create that created something 201 with `Location`, and a close 202 (section 8). |
| Exchange rates | ExchangeRate-API's free open endpoint, behind a config-selected provider | No key, daily rates, attribution required. Fetched in an activity, so each rate is recorded in workflow history (section 4). |
| Workflows | Temporal Go SDK, `temporal server start-dev` | Temporalite is archived; the CLI dev server replaces it. |
| Database | Encore-managed Postgres | Mirror of bill state, written before each acknowledgement. See section 7. |

Verified by spike: a connect-go handler behind an Encore v2 `{"type":"grpc"}` spec answers gRPC (h2c), Connect-JSON and
gRPC-Web through the `api` gateway.

## 3. Bill lifecycle (Decided)

```text
          CreateBill
              │
              ▼
           OPEN ──── AddLineItem (Update) ──┐
              │  ◄──────────────────────────┘
              │ CloseBill signal  OR  timer at period_end + grace (first wins)
              ▼
           CLOSED   (items frozen, total fixed, invoice persisted to Postgres)

charge_status, set once the bill is CLOSED; the bill stays CLOSED whatever the outcome:

           PENDING
              │ charge activity (retried within the charge retry window)
       ┌──────┴───────┐
       ▼              ▼
   SUCCEEDED        FAILED      (charge_completed_at records when, for either outcome)
```

- **Lifecycle and payment are separate fields.** `status` is only OPEN or CLOSED, so "closed bills" in the brief means
  `status = CLOSED` and includes every charged bill. `charge_status` reports the payment independently. One combined
  enum would have hidden charged bills from a CLOSED filter, duplicated status in a `charged_at` field, and left failed
  charges without a timestamp.

- **AddLineItem is a Temporal Update: synchronous request/response.** The API blocks while the workflow's validator and
  handler run, then returns the created line item or a rejection:
  - closed bill: `FAILED_PRECONDITION`, the correct gRPC code; over REST that is HTTP 400 under the standard
    Connect/Google mapping, not 409;
  - a month not yet started: `FAILED_PRECONDITION` (`PERIOD_NOT_STARTED`, HTTP 400);
  - a currency with no rate, or sub-minor precision: `INVALID_ARGUMENT` (HTTP 400);
  - no exchange rate to be had for a fee in another currency: `UNAVAILABLE` (`EXCHANGE_RATE_UNAVAILABLE`, HTTP 503);
  - no worker available, or Postgres unreachable, before the deadline: `UNAVAILABLE` (HTTP 503), never a false
    success. The client retries with the same idempotency key.
- **Closing is a Temporal Signal: asynchronous.** The brief asks for signals ("signalling that the end of the month has
  been reached"). The API returns as soon as the signal is delivered (HTTP 202 over REST) and the invoice is read with GetBill. Charging is asynchronous anyway, so
  clients already read the bill to see `charge_status`.
- **Backstop timer.** A durable timer at `period_end + grace` closes the bill if no signal arrives, for example when the
  scheduler that should send it has failed. Close is idempotent: the first trigger wins and later ones are no-ops.
- **Grace window is configurable.**
  - The service default is an Encore config value (24h).
  - CreateBill accepts an optional `close_grace_period`, validated to 0 to 7 days.
  - The effective value is fixed into the workflow input and stored on the bill, so a config change never alters an
    in-flight bill.
- Before closing, the workflow waits for in-flight Update handlers (`workflow.AllHandlersFinished`) so no accepted item
  is lost.

## 4. Money and currency (Decided)

- **One currency per bill, fees in any supported currency:** GEL (2 minor digits, tetri), USD (2, cents) or OMR (3,
  baisa). The bill's currency is fixed at creation, so its total is one sum in one currency and the charge is one
  payment. A fee in another supported currency is converted into the bill's when it is added. OMR is included
  deliberately: a 3-digit currency proves the precision rules are per currency, not a hard-coded "cents".
  - Considered and rejected: a total per currency (the charge would need several payments and the invoice several
    totals), and converting at close (the line items would show no bill-currency amount until then, and one rate would
    apply to a month of fees).
- **Wire type:** `google.type.Money` (`currency_code`, `units`, `nanos`). It's standard, interoperable and readable as
  JSON. protovalidate restricts every `currency_code` to the supported set.
- **Conversion:**
  - The workflow asks a `ConvertAmount` activity for the rate and the converted amount. Rates are fetched there, not
    in workflow code, so each is recorded in history and a replay reuses it. A fee in the bill's own currency skips
    the activity.
  - Rates come from ExchangeRate-API's free open endpoint (`open.er-api.com`): no key, one publication a day, and its
    terms require attribution, which the README and config give. The worker keeps each base currency's rates until
    the endpoint's next publication, as the endpoint asks.
  - The vendor is swappable. `internal/client/openerapi` only speaks the endpoint's API; the `openerapi` provider in
    `internal/exchange` adds the caching and maps vendor errors to `ErrUnsupportedPair` (not retried) or
    `ErrUnavailable` (retried). `exchange.New` builds whichever provider `exchange_rates.provider` names. Payments
    work the same way through `payment.New` and `payments.provider`.
  - Rates stay decimal text and are computed as `big.Rat`, never floats. The converted amount is rounded half-to-even
    to the bill currency's minor unit, once per line item, so the bill's total is the exact sum of its line items.
  - The line item stores `original_amount`, `exchange_rate` and `exchange_rate_at` beside the converted `amount`, so
    every conversion can be audited and an invoice shows what was submitted.
  - A retried add with a known idempotency key returns the original line item before any rate is fetched, so a retry
    never converts twice or at a different rate.
  - A currency the endpoint doesn't quote is `INVALID_LINE_ITEM` and not retried; an unreachable endpoint is retried
    briefly, then the add fails with `EXCHANGE_RATE_UNAVAILABLE` and nothing is stored.
- **Precision:** an amount that is not a whole number of minor units is rejected with `INVALID_ARGUMENT`.
  - USD 0.005 and OMR 1.2345 are rejected; OMR 1.234 is accepted and stored as 1234 baisa.
  - Rounding is the caller's business decision, and our totals stay exact.
- **Arithmetic:** `google.type.Money` is the type everywhere, but it has no arithmetic. `internal/money` converts an
  amount to `int64` minor units, adds with overflow checks and converts back. Postgres stores minor units (`bigint`)
  plus the currency code.
  - `float` is rejected: binary rounding errors.
  - `string` decimal is exact but needs decoding everywhere and has no arithmetic.
  - Arbitrary precision is unnecessary: `int64` minor units hold about 92 quadrillion.
- Summation uses an overflow-checked add; overflow fails the Update instead of wrapping.
- Line item amounts must be positive. Credits and adjustments are a later extension.
- Each currency's minor-unit exponent lives in one table. Adding a currency is one entry there plus the two
  protovalidate `in` lists in `bill_service.proto`; a test fails if they disagree.
- The conversion between `google.type.Money` and minor units also rejects mixed signs between `units` and `nanos`, as
  the type's contract requires.

## 5. Identity and idempotency (Decided)

- **Bill ID = UUIDv5 of `(customer_id, period_start)`** under a fixed namespace UUID, where `period_start` is 00:00
  UTC on the first day of the billing month. A customer has one bill per month; its currency is chosen by the first
  CreateBill.
  - Compact: a bill URL doesn't spell out the customer. It hides nothing, though: customer-scoped routes carry the
    customer ID, it is in every workflow input, and anyone with the code can derive an ID (section 9).
  - Deterministic: the same customer and month always produce the same ID, so the API reaches the workflow without a
    lookup.
  - Considered and rejected: the readable `bill/{customer_id}/{period_start}` (leaks the customer ID), and a random UUID
    (needs a lookup on every add and close, and one-bill-per-period must be enforced elsewhere).
- **Why not UUIDv7?** v7 is time-ordered and random, so two CreateBill calls for the same customer and period would get
  different IDs. That loses idempotent creation and the no-lookup addressing. v7's advantage, index locality on insert,
  barely matters for `bills`: one row per customer per month.
- **Line item IDs = UUIDv7**, generated in the workflow with a side effect so replay is deterministic. Line items are
  the high-volume table, so v7 keeps inserts index-local. Retries are already deduplicated by `idempotency_key`, so
  line item IDs need no determinism.
  - `ListBillLineItems` orders by `(created_at, id)`, not by ID alone. A v7 ID carries the worker's wall clock, which
    can run behind on another worker; `created_at` is `workflow.Now`, which never goes back within a bill.
- **Workflow ID = `bill-{bill_id}`**, with reuse policy *reject duplicate*. That enforces at most one bill per customer
  per month, and a closed bill's workflow is never started again.
- **CreateBill is idempotent.** The first call answers 201 with `Location`; a repeat of the same request returns the
  existing bill (200), so a client retrying after a lost reply needs no special handling. A request for the same
  customer and month with a different currency or grace period is `ALREADY_EXISTS` (409), with the existing bill ID
  and currency in the error. A request that leaves the grace period out matches any.
- **The `Initialise` Update is idempotent.** It stores the bill only the first time and reports `Created`, and it
  returns the stored bill either way, so the API compares the parameters without another read.
- **Line items carry a client-supplied `idempotency_key`**, in the body or the `Idempotency-Key` header; a request
  whose header and body keys differ is rejected. The workflow keeps a set of seen keys, so a retried Update
  returns the original line item instead of adding a duplicate.
  - The same key with a different description or amount is rejected (`IdempotencyKeyReused`, `ALREADY_EXISTS`, 409),
    so a client that reuses a key by mistake learns of it instead of silently losing a fee.
  - The check runs before the closed check: a retry of an item accepted before the bill closed still returns the
    original.
- **Periods** are calendar months, half-open `[first of the month, first of the next)` in UTC. CreateBill takes
  `billing_month` (`YYYY-MM`) and derives both ends, so a client can't send a period that isn't a month. A future month
  can be opened but takes no fees until it starts (`PERIOD_NOT_STARTED`); a month whose end plus grace period has
  passed can't be opened, since its timer would close it at once.

## 6. Workflow durability (Decided)

- When `GetContinueAsNewSuggested()` is set, the workflow continues-as-new with its full state, so a busy bill never
  hits the history limit. Before it does, it reads any Close signal still pending: a signal can arrive in the same
  workflow task as the suggestion, and continuing as new would drop it.
  - Known gap: the workflow waits for in-flight adds before continuing as new, and keeps accepting new ones meanwhile.
    Under adds arriving back to back on one bill without pause, that wait may not end and the history keeps growing.
    Pausing acceptance while continuing as new would fix it, at the cost of briefly rejecting adds.
- **Per-bill limits** are fixed into the workflow input at creation, like the grace period:
  - `max_line_items_bytes` (default 1.5 MB): the workflow carries every line item through continue-as-new, and that
    input must stay within Temporal's payload limit (2 MB). The workflow keeps an upper bound of its items' encoded
    size, counting each character of text at the size ProtoJSON may write it (a control character as a six-byte
    escape). The bound is computed, not measured, because ProtoJSON varies its whitespace from run to run and a
    measured size could decide differently on replay.
  - `max_line_items` (default 5,000): a plain count cap beside it.
  - Past either, AddLineItem fails with `TooManyLineItems` (`RESOURCE_EXHAUSTED`, HTTP 429).
  - `charge_retry_window` (default 2 minutes, short for demos): how long a failing charge is retried, with backoff up to
    10s between attempts, before the bill is marked `FAILED`. A declined payment fails at once.
- Workflow code is deterministic: no `time.Now`, no map iteration order in output, and line items kept in a slice.
- Activities:
  - `RecordBill`: inserts the bill row, in the `Initialise` Update (or at close, for a bill never initialised).
  - `ConvertAmount`: the exchange rate and converted amount for a fee in another currency (section 4).
  - `RecordLineItem`: inserts the line item and the new bill total in one transaction (section 7).
  - `FinaliseBill`: persists the frozen invoice at close.
  - `ChargeBill`: mocked payment provider, retried with backoff within the charge retry window. It is passed the
    whole bill; a real provider must use the bill ID as its idempotency key. The fake ignores it.
  - `RecordBillCharge`: persists the charge outcome.
- Retries: `RecordBill` and `RecordLineItem` have a caller waiting, so they give up after three attempts and the
  Update fails with `StorageUnavailable` (`UNAVAILABLE`). That takes about a second when Postgres refuses at once, but
  up to 15 seconds (three 5-second timeouts) when it hangs. That is longer than the API's `workflow_timeout` (10s),
  so the client then gets `WORKFLOW_UNAVAILABLE` and the add may still be stored afterwards; a retry with the same
  idempotency key returns it. `FinaliseBill` and `RecordBillCharge` have no caller waiting, so they retry until they
  succeed.
- **Versioning.** Bills stay open for a month or more, so a worker deployed mid-period replays histories its
  predecessor wrote. A change that makes the workflow decide differently goes behind `workflow.GetVersion`, and its
  old branch stays until no bill that started before it remains open. `TestBillWorkflow_ReplaysRecordedHistories`
  replays recorded histories (`internal/workflow/testdata/histories`) through the current code, so such a change
  fails CI if it isn't versioned.

## 7. State and storage (Decided)

Temporal decides; Postgres mirrors every acknowledged change synchronously. Temporal is the first-class store of bill
state as the brief asks: it validates, orders, closes and charges. Postgres holds a copy that is never behind what a
client has been told, and it is the permanent record after Temporal's retention deletes the closed workflow (1 day on
the dev server).

### Write path: CreateBill

CreateBill uses Temporal's Update-with-Start. It starts the workflow and waits on an `Initialise` Update that runs
`RecordBill`, so the API replies only once the bill row exists. A GetBill straight after CreateBill never 404s.

The API reads Postgres first and answers from the stored bill if there is one. Without that check, a CreateBill after
retention has deleted a closed bill's workflow would start a fresh workflow and reopen the bill. The reject-duplicate
reuse policy covers the gap between the read and the start: a bill whose workflow finished in between is answered from
storage too.

### When the workflow is gone

A closed bill's workflow finishes, and retention later deletes it. The API asks Postgres why a workflow isn't running:

| Call | Bill stored and closed | No bill stored |
| --- | --- | --- |
| `CreateBill` | the stored bill, or 409 if the parameters differ | starts the workflow |
| `AddLineItem` | `FAILED_PRECONDITION` (`BILL_CLOSED`) | `NOT_FOUND` |
| `CloseBill` | success: closing a closed bill is a no-op | `NOT_FOUND` |

An open bill with no running workflow should not happen; it is logged and reported as `INTERNAL`.

### Write path: AddLineItem

1. The Update validator rejects a closed bill, a month not yet started or bad precision. Nothing is written.
2. A fee in another currency is converted by the `ConvertAmount` activity (section 4). A failure stops here, with
   nothing written.
3. The handler takes a workflow mutex, so line items for one bill are recorded strictly one at a time.
4. It runs `RecordLineItem`, which in one Postgres transaction:
   - upserts the item on `(bill_id, idempotency_key)`, replacing any row already stored under that key with the
     workflow's version (see orphan rows below);
   - sets the bill's total and line item count, guarded by `where line_item_count <= $new_count`. The count rises with
     every accepted item, so it doubles as the version: no separate `version` column. Equal counts are allowed so the
     workflow's write replaces an orphan's.
5. Only after the activity succeeds does the handler add the item to the workflow state and reply.

Why save first, then update the workflow:

- **Failure leaves nothing to undo.** Temporal does not roll back workflow memory when an Update handler returns an
  error. If the item were added first and the save then failed, the handler would have to remove it by hand.
- **No phantom items.** A workflow Query, or the close path, never sees an item that might still fail to persist.
- **Acceptance is still decided up front.** The validator has already accepted the item. A close signal that arrives
  mid-save waits for in-flight handlers (`workflow.AllHandlersFinished`), so it cannot slip between the save and the
  in-memory add.

The activity retries briefly. If Postgres stays unreachable, the Update fails with `UNAVAILABLE` (503) and the workflow
state is unchanged. The client retries with the same idempotency key, and the upsert rewrites the same row.

### Trade-offs

- **Latency:** every add costs one Postgres transaction before it is acknowledged, and adds to one bill are recorded
  strictly one at a time (the workflow mutex), so one bill's throughput is bounded by that round trip.
- **Availability:** adds fail while Postgres is down, by design. A fee is never acknowledged unless it is durably
  recorded and listable. Closing and the backstop timer don't depend on Postgres being up at that moment: `FinaliseBill`
  is retried until it succeeds.
- **Orphan rows:** a row can be committed while the activity's reply is lost and the Update then fails. If the client
  never retries, Postgres holds an item the workflow doesn't. At close, `FinaliseBill` is given the IDs of the
  workflow's items, stores the workflow's total and count, and deletes every row not in that set, so the invoice always
  equals the workflow. Before close, such a row can appear in reads, and the stored total can include it.
  - A `RecordLineItem` attempt can also commit after Temporal has given up on it, even after the bill is closed. Its
    transaction locks the bill row and refuses a closed bill (`ErrBillClosed`), so a late write never changes an
    invoice.
  - If the client does retry, the workflow gives the item a new ID. The upsert must replace the orphan with that
    version: if it kept the old row, `FinaliseBill` would delete the real item as an orphan.

### Read path

All reads (GetBill, GetCurrentBill, ListBills, ListBillLineItems) come from Postgres. Every acknowledged change is
already there, so there is no projection lag. The workflow Query stays available for debugging.

### Database access (Decided)

Queries use Encore's own Postgres API (`db.Query`, `db.QueryRow`, `Scan`, `db.Begin`) with `$n` parameters:

- traced by Encore;
- uses Encore's write and primary-read handles (`db.Write()` / `db.ReadPrimary()`). Reads use the primary because a
  replica could lag behind a write the client has already been told about;
- idiomatic for Encore reviewers.

sqlc was considered and rejected. Encore v2's handle returns its own row types, so sqlc would need a separate `pgxpool`
from `db.ConnectionString()`, which bypasses Encore's handles and tracing. Repository tests run against `encoretest`'s
per-test database, which catches SQL errors that sqlc would have caught at compile time. They need `encore test`, which
provisions that database in Docker, so `make test` and CI run the whole suite through it.

### Schema conventions

- Enum columns are `varchar` holding the value's `key` option from `fees/v1/options.proto` (`open`,
  `period_ended`), read and written through protoreflect. The zero value has no key and is stored as `null`.
  - Keys survive renaming an enum value, and read well in SQL. Numbers would be opaque, and full names repeat the
    enum's prefix.
  - A test checks every non-zero value has a key, unique within its enum.
- Migrations run on Encore's built-in runner, not a separate tool such as goose or golang-migrate: Encore applies them
  locally, on deploy and to every `encoretest` database. Files are `NNNNNN_<verb>_<object>.up.sql` with a matching
  `.down.sql`: sequential, zero-padded to six digits so they sort, one table or change per file.
- SQL is written in lowercase, keywords and types included, in migrations and in Go.
- Money is `bigint` minor units plus `currency_code`; timestamps are `timestamptz`; the grace period is `bigint`
  nanoseconds, exact for a Go `time.Duration`.
- Page tokens are base64url-encoded `fees.storage.v1.PageToken` messages: a layout version, the last row's sort key
  (time, then ID) and a digest of the listing's filters. They are not signed: they hold nothing a caller can't
  already read. A token is `INVALID_ARGUMENT` when:
  - its version isn't the current one, so a later change to the sort order can't misread old tokens;
  - it was issued for other filters;
  - its sort time is missing or its ID isn't a UUID, so a crafted token fails as the caller's error, not the query's.
- Periods can't overlap: each bill is one calendar month and the bill ID is derived from the customer and the month.
  `GetCurrentBill` returns the customer's open bill that accepts fees now: its month has started and its grace period
  after the month's end has not run out. Last month's bill in its grace period overlaps this month's; the newer month
  wins.
- Line items keep the conversion: `original_amount_minor` and `original_currency_code` as submitted, `exchange_rate`
  as `numeric` (exact, the provider's decimal text), and `exchange_rate_at`. A fee in the bill's currency stores itself
  as the original and a rate of 1.

### State rules in the schema

The workflow is the state machine, and it only writes consistent rows. Check constraints make Postgres refuse any row
it could not have produced, so a bug or a manual edit can't leave a bill in an impossible state:

| Constraint | Rule |
| --- | --- |
| `bills_status_known`, `bills_close_reason_known`, `bills_charge_status_known` | each enum column holds only a known key |
| `bills_open_has_no_close` | an open bill has no close reason, close time, charge status or charge time |
| `bills_closed_has_close` | a closed bill has a close reason, a close time and a charge status |
| `bills_charge_completed_with_outcome` | a charge has a completion time exactly when it is `succeeded` or `failed` |

`RecordBillCharge` also refuses to overwrite a final outcome: a charge that succeeded or failed stays that way.

### Lifecycle events

`bills_events` is an append-only log of each bill's transitions: `opened`, `closed`, `charge_succeeded`,
`charge_failed`. Each row is written in the same transaction as the transition, with a snapshot of the bill's status,
close reason, charge status, total and line item count, plus when the transition happened in the workflow
(`occurred_at`) and when it was stored (`recorded_at`). A bill has at most one row per event, so an activity retry adds
nothing. Triggers refuse `update`, `delete` and `truncate`, so the log can only grow. It records what happened to a
bill, not who caused it (section 9).


### Tables and queries

- Tables: `bills`, `bills_line_items`, `bills_events`. Names are plural; a child table starts with its owner's plural name.
- Queries:
  - `InsertBill` (and its `opened` event)
  - `RecordLineItem`: upserts the item and sets the total, guarded by line item count, in one transaction
  - `FinaliseBill` (status, total, `closed_at`, `charge_status = PENDING`, drops orphan items, `closed` event)
  - `RecordBillCharge` (`charge_status` SUCCEEDED or FAILED, `charge_completed_at`, the charge event; never overwrites
    a final outcome)
  - `GetBill`
  - `GetCurrentBill`
  - `ListBills` (filters + keyset pagination)
  - `ListBillLineItems` (keyset pagination)

## 8. API surface (Decided)

| RPC | REST | Semantics |
| --- | --- | --- |
| `CreateBill` | `POST /v1/customers/{customer_id}/bills` | Opens the customer's bill for `billing_month` and starts its workflow: 201 with `Location`. A repeat returns the existing bill (200); 409 (`ALREADY_EXISTS`) if the currency or grace period differs. |
| `GetBill` | `GET /v1/bills/{bill_id}` | Status, charge status, total, line item count, timestamps. |
| `GetCurrentBill` | `GET /v1/customers/{customer_id}/bills:current` | The customer's open bill accepting fees now, so fee producers needn't track bill IDs. The newer month wins during a grace period. 404 if none. |
| `ListBills` | `GET /v1/customers/{customer_id}/bills`, also `GET /v1/bills` | Filters: status, currency. Newest period first, keyset pagination. |
| `AddLineItem` | `POST /v1/bills/{bill_id}/line-items` | Update; converts a fee in another currency. The key may come in an `Idempotency-Key` header. 400 if closed or not started (`FAILED_PRECONDITION`) or on currency or precision errors (`INVALID_ARGUMENT`); 503 if no rate can be had. |
| `ListBillLineItems` | `GET /v1/bills/{bill_id}/line-items` | Paginated, so large bills don't bloat GetBill. |
| `CloseBill` | `POST /v1/bills/{bill_id}:close` | Signal; 202 once delivered, since closing and charging finish asynchronously. Closing a closed bill succeeds. |

**REST status codes.** Vanguard transcodes the gRPC contract and answers every success with 200. A middleware on the
REST routes only rewrites a successful POST: to 201 when the handler set `Location` (CreateBill sets it only when it
created the bill), and to 202 for `:close`. Errors and the other protocols are untouched.

Response messages carry no `bool success` fields: a Connect error code reports failure, and a successful call is the
success.

### Errors (Decided)

Every error the service raises carries a `google.rpc.ErrorInfo` detail with domain `fees.majidmvulle` and a stable
reason. Clients branch on the reason, never on the message. Errors from request validation (protovalidate) carry its
own `buf.validate.Violations` detail instead, listing every broken rule with its field, rule ID and message.

REST error bodies leave out empty fields. Vanguard's JSON codec writes every field, which suits responses but filled
each violation with `"keyType": null` and the like; a REST codec in `internal/server` writes `google.rpc.Status`
bodies, which are always errors, without them. Turning empty fields off everywhere was rejected: successful responses
would lose zero totals, zero counts and `UNSPECIFIED` enums, and their shape would change.

| Reason | Code (HTTP) | When |
| --- | --- | --- |
| `BILL_NOT_FOUND` | `NOT_FOUND` (404) | no such bill, or no current bill for the customer |
| `BILL_EXISTS` | `ALREADY_EXISTS` (409) | CreateBill differs from the bill already there in currency or grace period; metadata `bill_id`, `currency_code` |
| `BILL_CLOSED` | `FAILED_PRECONDITION` (400) | a line item for a closed bill |
| `PERIOD_NOT_STARTED` | `FAILED_PRECONDITION` (400) | a line item for a bill whose month has not started |
| `INVALID_LINE_ITEM` | `INVALID_ARGUMENT` (400) | a currency the rate provider doesn't quote, sub-minor precision, total overflow |
| `IDEMPOTENCY_KEY_REUSED` | `ALREADY_EXISTS` (409) | the key was used for a different line item |
| `TOO_MANY_LINE_ITEMS` | `RESOURCE_EXHAUSTED` (429) | the bill reached its line item limit |
| `INVALID_PERIOD` | `INVALID_ARGUMENT` (400) | a `billing_month` that isn't `YYYY-MM`, or whose end plus grace period has passed |
| `INVALID_PAGE_TOKEN` | `INVALID_ARGUMENT` (400) | a token from another query, or tampered with |
| `BILL_NOT_READY` | `UNAVAILABLE` (503) | the bill's workflow has not stored it yet; retry |
| `STORAGE_UNAVAILABLE` | `UNAVAILABLE` (503) | Postgres failed while an add or a create waited on the workflow; retry |
| `EXCHANGE_RATE_UNAVAILABLE` | `UNAVAILABLE` (503) | no exchange rate could be fetched for a fee in another currency; retry |
| `WORKFLOW_UNAVAILABLE` | `UNAVAILABLE` (503) | Temporal unreachable, or the workflow did not answer within `workflow_timeout` (typically no worker); retry |

Anything else is `INTERNAL` with a generic message; the cause is logged, never returned. That includes Postgres
failing on a read, or on CreateBill's first lookup: the handler can't tell an outage from a bug there, so it doesn't
promise that a retry will help.

Metadata names what the error is about where the API knows it: `bill_id` on `BILL_EXISTS`, and on `BILL_NOT_FOUND` or
`BILL_CLOSED` answered from storage; `customer_id` when GetCurrentBill finds nothing. Rejections
that come from the running workflow carry no metadata; the request already names the bill.

### Validation and third-party protos (Decided)

Validation happens in three layers:

1. **Request shape: protovalidate**, before any handler runs. Rules live in `bill_service.proto` as annotations: UUID
   bill IDs, the supported currencies, positive amounts, field lengths, the `billing_month` format, page size.
   `connectrpc.com/validate` enforces them identically for gRPC, Connect and REST, and clients see them in the contract.
2. **Business rules: Go**, in the handler and the workflow. These depend on the bill's state, which annotations
   can't see: the month has started, no sub-minor precision, overflow-checked sums, the bill is still open,
   idempotency keys, conversion.
3. **Storage: database constraints** as the last guard: unique keys, positive amounts and rates, and the state rules
   in section 7.

Tag-based Go validators (govalidator, go-playground/validator) were rejected: protoc-gen-go owns the generated
structs, so tags could only be injected by post-processing the generated code or by copying every request into a
hand-written struct. Either way the rules would leave the contract.

**Why `third_party/proto` is committed.** Encore compiles the protos with its own compiler, not buf, and cannot
resolve buf registry dependencies. Every file the contract imports must therefore exist on disk under an import root
Encore reads; `encore.app.json` declares `third_party/proto` as that root. It holds exactly the files the contract
imports:

| File | Needed for |
| --- | --- |
| `google/api/annotations.proto`, `google/api/http.proto` | REST bindings Vanguard serves |
| `google/type/money.proto` | `google.type.Money` amounts |
| `buf/validate/validate.proto` | protovalidate rules |

`google/protobuf/*` (timestamp, duration) ships with Encore and needs no copy. The files are never edited by hand:
`make proto-deps` re-exports them from the versions pinned in `buf.lock`, and the generated-code check in CI fails if
the committed copies drift from those versions. buf itself still resolves the same dependencies from the registry
when generating Go code, so both compilers see identical definitions.

## 9. Deliberately out of scope

Omitted to keep the exercise focused. Each would be required before production.

- **Authentication.** Every caller is trusted. Encore v2 gateway middleware plus a `reqctx` field (Encore's per-request context) is where service
  identity (mTLS or signed tokens) would be checked and passed downstream.
- **Authorization and tenancy.** Nothing restricts which caller may create bills for, add fees to, or read a given
  customer. Fee producers should be scoped to the fee types they own.
- **Enumerable identifiers.** Bill IDs derived from `customer_id` and period are guessable. Without authorization, any
  caller can read any customer's bill.
- **Who did it.** `bills_events` records each bill's transitions, but neither it nor the line items record which
  service or user caused them.
- **Production exchange rates.** The free endpoint publishes once a day, is rate-limited and offers no SLA. A bank
  would use a paid feed or its own rates, and might add a spread.
- **Real payment provider, credits and refunds, tax.**

## 10. Repository layout

The fees service is the only service, so it sits at the repository root and uses the standard Go layout. Encore allows
a service at the app root with the gateway manifest beside it; `encore.service.json` points Encore at `cmd/server`.

```text
encore.app.json                    # app manifest; proto import root third_party/proto
encore.service.json                # the fees service: grpc spec, REST under /v1, worker "temporal"
encore.gateway.json                # the "api" gateway
fees.config.toml                   # Temporal, providers, default grace period, limits, timeouts
buf.yaml, buf.gen.yaml             # buf module at proto/, generating into gen/go
cmd/
  server/main.go                   # API process: encore.Run
  worker/main.go                   # Temporal worker, run by Encore as the service's worker "temporal"
internal/
  config/                          # the service config, read from fees.config.toml
  server/                          # one connect server: connecthttp + Vanguard, validation, REST status and codec
  handler/                         # the API: writes through the workflow client, reads from the repository, errors
  client/                          # vendor clients that speak one API each, and the shared HTTP client
  exchange/                        # exchange-rate providers and the config-driven New; openerapi caches per publication
  payment/                         # payment providers and New; the fake declines or fails by customer ID
  money/                           # exact arithmetic on google.type.Money, currency table, half-even conversion
  workflow/                        # bill workflow, activities, the client the API calls it through
  repository/                      # the fees database, its queries and migrations/
proto/fees/v1/                     # the public contract
proto/fees/workflow/v1/            # workflow-only messages: limits, carried state, activity inputs; no service
proto/fees/storage/v1/             # storage-only messages: the page token; no service
gen/go/                            # generated protobuf + connect code
third_party/proto/                 # googleapis + protovalidate files, exported by `make proto-deps`
docs/
```

Code conventions:

- **The protobuf messages are the domain types**, in the handler, workflow and storage alike. There is no
  parallel set of Go structs to keep in step.
  - Workflow-only data lives in `fees.workflow.v1`, which defines no service and is never exposed by the gateway.
  - Temporal's default data converter stores proto messages as ProtoJSON, so workflow history stays readable (enum
    names, not numbers). Proto's field numbering is what lets that history survive later contract changes.
  - Postgres stores each enum value's `key` option (see section 7).
  - The one helper layer is `internal/money`, because `google.type.Money` has no arithmetic.
- Tests are `package x_test` and exercise the exported API only.
- Interfaces are declared, unexported, in the package that consumes them (`billStore`, `paymentProvider`,
  `exchangeRates` in `internal/workflow`). Implementations elsewhere satisfy them implicitly and never import them.
  The one exception is a provider factory's return type (`exchange.Provider`, `payment.Provider`): `New` must return
  one type whichever provider it builds. Consumers still declare their own interfaces.
- GoMock for collaborators, generated in source mode into the `_test` package, so mocks stay out of the build and tests
  still use only the exported API. No test-only production code: tests fake the external boundary instead.
- Declaration order in each file: constants, variables, interfaces and types, constructors, public functions and
  methods, private methods, private functions.
- Names say what they do: no vague `normalize` / `parse` / `map` / `details`.

## 11. Quality gates (Decided)

- **golangci-lint v2.16.0**, the first release that reads Go 1.27.4 export data.
  - Strict thresholds: cyclop 10, gocognit 10, nestif 5, lll 120, plus varnamelen, wsl_v5, testpackage and exhaustive.
  - `errcheck`, `govet`, `staticcheck` and `unused` are on, and test files are linted so `testpackage` applies.
  - Three `nolint` comments, each with its reason: two `nilnil` returns where nil means "none" and is not an error,
    and the currency table's magic numbers. Test files are exempt from `cyclop`.
- **buf lint** (STANDARD + COMMENTS) and **buf breaking** against `main`.
- **govulncheck** and `go vet`.
- **Generated code check**: `buf generate` and `go generate` (mocks) leave no diff.
- **Tests:**
  - Workflow tests with Temporal's `testsuite` and time skipping: timer backstop, late Update rejection,
    continue-as-new, no state change when `RecordLineItem` fails, charge declines and
    the retry window.
  - A replay test that runs recorded histories through the current workflow code (section 6, versioning).
  - Handler and workflow client tests with GoMock.
  - Repository tests with `encoretest`, run through `encore test`.
  - Server tests over REST and the Connect protocol.
  - End to end: run by hand against the dev server, following the README's walkthrough. Not automated: it needs a
    running Temporal server and worker, which `encore test` doesn't start.
- **Makefile** targets: `run`, `temporal`, `test`, `lint`, `proto`, `generate`, `check`; `make help` lists them all.
- **GitHub Actions**: proto lint and breaking, golangci-lint, tests, generated-code check.

## 12. Delivery plan (done)

Branches `<type>/<short-description>` off `main`, one PR per milestone, merged with a merge commit so every conventional commit
stays visible. Every commit builds and passes lint and tests.

1. `docs/architecture-plan`: this document.
2. `chore/scaffold`: Encore v2 app, gateway, Makefile, golangci, CI workflows.
3. `feat/proto-contract`: protos for section 8, buf config, gRPC reflection, proto CI job. buf rejects a module with no
   `.proto` files, so its config lands with the first proto.
4. `feat/money`: Money model, currency table, `google.type.Money` conversion, overflow-checked arithmetic, tests.
5. `feat/bill-workflow`: workflow, Update, Signal, timer, activities, testsuite tests.
6. `feat/bill-storage`: migrations, queries, record and finalise activities, tests.
7. `feat/bill-api`: the API handler, workflow client, worker, config, fake payments, error mapping, tests.
8. `docs/readme`: run and test guide, design rationale, Encore v1 vs v2, followed by an AI critical review pass.

Then, from reviewing the result against the brief:

9. `feat/monthly-billing-period`: bills by calendar month (`billing_month`); no fees before the month, no bills for a
   month already over.
10. `feat/currency-conversion`: fees in any supported currency, converted into the bill's; one bill per customer per
    month.
11. `feat/bill-lifecycle-guards`: the state rules as check constraints, and the `bills_events` log.
12. `feat/rest-semantics`: 201 with `Location`, 202 on close, the `Idempotency-Key` header.
13. `refactor/provider-clients`: vendor clients behind config-selected exchange-rate and payment providers.
14. `fix/rest-error-json`: REST error bodies without empty fields.
