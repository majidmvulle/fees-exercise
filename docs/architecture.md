# Fees API: Architecture and Plan

Written as the plan before the code and kept in step with it. Sections marked **Decided** were agreed during planning
and are built as described.

## 1. Problem

A Fees API that opens one bill per customer per billing period, accrues line items progressively, closes the bill at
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
| REST | Vanguard v0.6, driven by `google.api.http` annotations | Answers the brief's "RESTful" ask without a second contract. Successful REST calls always return 200 (no per-route 201/202). |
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
  - currency mismatch or sub-minor precision: `INVALID_ARGUMENT` (HTTP 400);
  - no worker available, or Postgres unreachable, before the deadline: `UNAVAILABLE` (HTTP 503), never a false
    success. The client retries with the same idempotency key.
- **Closing is a Temporal Signal: asynchronous.** The brief asks for signals ("signalling that the end of the month has
  been reached"). The API returns as soon as the signal is delivered (HTTP 200 over REST) and the invoice is read with GetBill. Charging is asynchronous anyway, so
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

- **One currency per bill:** GEL (2 minor digits, tetri), USD (2, cents) or OMR (3, baisa). Fixed at creation. No FX
  anywhere. OMR is included deliberately: a 3-digit currency proves the precision rules are per currency, not a
  hard-coded "cents".
- **Wire type:** `google.type.Money` (`currency_code`, `units`, `nanos`). It's standard, interoperable and readable as
  JSON. protovalidate restricts the bill's `currency_code` to the supported set; a line item amount in any other
  currency is rejected by the workflow, which compares it with the bill's.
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
- Each currency's minor-unit exponent lives in one table. Adding a currency is one entry there plus the three
  protovalidate `in` lists in `bill_service.proto`; a test fails if they disagree.
- The conversion between `google.type.Money` and minor units also rejects mixed signs between `units` and `nanos`, as
  the type's contract requires.

## 5. Identity and idempotency (Decided)

- **Bill ID = UUIDv5 of `(customer_id, currency_code, period_start)`** under a fixed namespace UUID. The currency is
  part of it because a customer can hold bills in several currencies for the same period.
  - Compact: a bill URL doesn't spell out the customer. It hides nothing, though: customer-scoped routes carry the
    customer ID, it is in every workflow input, and anyone with the code can derive an ID (section 9).
  - Deterministic: the same customer, currency and period always produce the same ID, so the API reaches the workflow without a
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
  per currency per period, and a closed bill's workflow is never started again.
- **CreateBill is idempotent.** A repeat of the same request returns the existing bill (200), so a client retrying
  after a lost reply needs no special handling. A request for the same customer, currency and period start with a
  different period end or grace period is `ALREADY_EXISTS` (409), with the existing bill ID in the error. A request
  that leaves the grace period out matches any.
- **The `Initialise` Update is idempotent.** It stores the bill only the first time and reports `Created`, and it
  returns the stored bill either way, so the API compares the parameters without another read.
- **Line items carry a client-supplied `idempotency_key`.** The workflow keeps a set of seen keys, so a retried Update
  returns the original line item instead of adding a duplicate.
  - The same key with a different description or amount is rejected (`IdempotencyKeyReused`, `ALREADY_EXISTS`, 409),
    so a client that reuses a key by mistake learns of it instead of silently losing a fee.
  - The check runs before the closed check: a retry of an item accepted before the bill closed still returns the
    original.
- **Periods** are half-open `[period_start, period_end)` in UTC.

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

1. The Update validator rejects a closed bill, a currency mismatch or bad precision. Nothing is written.
2. The handler takes a workflow mutex, so line items for one bill are recorded strictly one at a time.
3. It runs `RecordLineItem`, which in one Postgres transaction:
   - upserts the item on `(bill_id, idempotency_key)`, replacing any row already stored under that key with the
     workflow's version (see orphan rows below);
   - sets the bill's total and line item count, guarded by `where line_item_count <= $new_count`. The count rises with
     every accepted item, so it doubles as the version: no separate `version` column. Equal counts are allowed so the
     workflow's write replaces an orphan's.
4. Only after the activity succeeds does the handler add the item to the workflow state and reply.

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
- Overlapping periods for one customer are allowed, and nothing stops them. `GetCurrentBill` takes a currency and
  returns that currency's open bill that accepts fees now: its period has started and its grace period after the end
  has not run out. Last period's bill in its grace period overlaps this period's; the latest period start wins.
  - Known gap: two overlapping bills in one currency can charge a customer twice for the same days. Preventing it
    needs an exclusion constraint, and the workflow would then have to handle a create that fails after it started;
    that is left to the caller that creates bills.


### Tables and queries

- Tables: `bills`, `bills_line_items`. Names are plural; a child table starts with its owner's plural name.
- Queries:
  - `InsertBill`
  - `RecordLineItem`: upserts the item and sets the total, guarded by line item count, in one transaction
  - `FinaliseBill` (status, total, `closed_at`, `charge_status = PENDING`, drops orphan items)
  - `RecordBillCharge` (`charge_status` SUCCEEDED or FAILED, `charge_completed_at`)
  - `GetBill`
  - `GetCurrentBill`
  - `ListBills` (filters + keyset pagination)
  - `ListBillLineItems` (keyset pagination)

## 8. API surface (Decided)

| RPC | REST | Semantics |
| --- | --- | --- |
| `CreateBill` | `POST /v1/customers/{customer_id}/bills` | Starts the workflow. A repeat returns the existing bill; 409 (`ALREADY_EXISTS`) if it differs. |
| `GetBill` | `GET /v1/bills/{bill_id}` | Status, charge status, total, line item count, timestamps. |
| `GetCurrentBill` | `GET /v1/customers/{customer_id}/bills:current?currency_code=USD` | The customer's open bill in a currency, so fee producers needn't track bill IDs. Latest period start wins on overlap. 404 if none. |
| `ListBills` | `GET /v1/customers/{customer_id}/bills`, also `GET /v1/bills` | Filters: status, currency. Newest period first, keyset pagination. |
| `AddLineItem` | `POST /v1/bills/{bill_id}/line-items` | Update. 400 if closed (`FAILED_PRECONDITION`) or on currency or precision errors (`INVALID_ARGUMENT`). |
| `ListBillLineItems` | `GET /v1/bills/{bill_id}/line-items` | Paginated, so large bills don't bloat GetBill. |
| `CloseBill` | `POST /v1/bills/{bill_id}:close` | Signal; returns once delivered. Closing a closed bill succeeds. |

Response messages carry no `bool success` fields: a Connect error code reports failure, and a successful call is the
success.

### Errors (Decided)

Every error the service raises carries a `google.rpc.ErrorInfo` detail with domain `fees.majidmvulle` and a stable
reason. Clients branch on the reason, never on the message. Errors from request validation (protovalidate) carry its
own `buf.validate.Violations` detail instead.

| Reason | Code (HTTP) | When |
| --- | --- | --- |
| `BILL_NOT_FOUND` | `NOT_FOUND` (404) | no such bill, or no current bill for the customer and currency |
| `BILL_EXISTS` | `ALREADY_EXISTS` (409) | CreateBill differs from the bill already there; metadata `bill_id` |
| `BILL_CLOSED` | `FAILED_PRECONDITION` (400) | a line item for a closed bill |
| `INVALID_LINE_ITEM` | `INVALID_ARGUMENT` (400) | currency mismatch, sub-minor precision, total overflow |
| `IDEMPOTENCY_KEY_REUSED` | `ALREADY_EXISTS` (409) | the key was used for a different line item |
| `TOO_MANY_LINE_ITEMS` | `RESOURCE_EXHAUSTED` (429) | the bill reached its line item limit |
| `INVALID_PERIOD` | `INVALID_ARGUMENT` (400) | a period timestamp finer than a microsecond, which Postgres can't store |
| `INVALID_PAGE_TOKEN` | `INVALID_ARGUMENT` (400) | a token from another query, or tampered with |
| `BILL_NOT_READY` | `UNAVAILABLE` (503) | the bill's workflow has not stored it yet; retry |
| `STORAGE_UNAVAILABLE` | `UNAVAILABLE` (503) | Postgres failed while an add or a create waited on the workflow; retry |
| `WORKFLOW_UNAVAILABLE` | `UNAVAILABLE` (503) | Temporal unreachable, or the workflow did not answer within `workflow_timeout` (typically no worker); retry |

Anything else is `INTERNAL` with a generic message; the cause is logged, never returned. That includes Postgres
failing on a read, or on CreateBill's first lookup: the handler can't tell an outage from a bug there, so it doesn't
promise that a retry will help.

Metadata names what the error is about where the API knows it: `bill_id` on `BILL_EXISTS`, and on `BILL_NOT_FOUND` or
`BILL_CLOSED` answered from storage; `customer_id` and `currency_code` when GetCurrentBill finds nothing. Rejections
that come from the running workflow carry no metadata; the request already names the bill.

### Validation and third-party protos (Decided)

Validation happens in three layers:

1. **Request shape: protovalidate**, before any handler runs. Rules live in `bill_service.proto` as annotations: UUID
   bill IDs, the supported currencies, positive amounts, field lengths, `period_end_at > period_start_at`, page size.
   `connectrpc.com/validate` enforces them identically for gRPC, Connect and REST, and clients see them in the contract.
2. **Business rules: Go**, in the handler and the workflow. These depend on the bill's state, which annotations
   can't see: the currency matches the bill, no sub-minor precision, overflow-checked sums, the bill is still open,
   idempotency keys.
3. **Storage: database constraints**, such as unique keys, as the last guard.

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
- **Audit trail.** Line items don't record which service or user added them.
- **Real payment provider, FX, credits and refunds, tax.**

## 10. Repository layout

The fees service is the only service, so it sits at the repository root and uses the standard Go layout. Encore allows
a service at the app root with the gateway manifest beside it; `encore.service.json` points Encore at `cmd/server`.

```text
encore.app.json                    # app manifest; proto import root third_party/proto
encore.service.json                # the fees service: grpc spec, REST under /v1, worker "temporal"
encore.gateway.json                # the "api" gateway
fees.config.toml                   # Temporal address and task queue, default grace period, limits, timeouts
buf.yaml, buf.gen.yaml             # buf module at proto/, generating into gen/go
cmd/
  server/main.go                   # API process: encore.Run
  worker/main.go                   # Temporal worker, run by Encore as the service's worker "temporal"
internal/
  config/                          # the service config, read from fees.config.toml
  server/                          # one connect server: connecthttp + Vanguard, validation, health, reflection
  handler/                         # the API: writes through the workflow client, reads from the repository, errors
  payment/                         # fake payment provider: declines and outages chosen by customer ID
  money/                           # exact arithmetic on google.type.Money, currency table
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
- Interfaces are declared, unexported, in the package that consumes them (`billStore`, `paymentProvider` in
  `internal/workflow`). Implementations elsewhere satisfy them implicitly and never import them.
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
