# Fees API: Architecture and Plan

Status of each section: **Decided** (agreed during planning) or **Proposed** (default chosen, open for review).

## 1. Problem

A Fees API that opens one bill per customer per billing period, accrues line items progressively, closes the bill at
period end, and exposes the final invoice (total and line items). Temporal is the first-class store of bill state; one
bill is one workflow.

Requirements from both briefs:

1. Create a bill at the start of a period.
2. Add line items to an open bill.
3. Close an active bill, showing the total and every line item charged.
4. Reject line items once the bill is closed.
5. Query open and closed bills.
6. Multi-currency: GEL and USD (we add AED).
7. Encore, Temporal (local dev server), Temporal signals, README, unit tests.

## 2. Stack (Decided)

| Concern | Choice | Why |
| --- | --- | --- |
| Language | Go 1.27 | Required. |
| Platform | Encore **v2** (`sdk.encore.dev/v2`) | Current Encore release. Native gRPC spec, generated typed gRPC clients for internal callers, declared `workers` for the Temporal worker. The brief links v1 docs; the README explains the choice. |
| Contract | Protobuf + buf + protovalidate | Same as brokerbase: one contract, validation at the edge. |
| Transport | connect-go **v1** | One handler serves gRPC, gRPC-Web and Connect. Internal services use gRPC; v1 because Vanguard targets it. |
| REST | Vanguard transcoding from `google.api.http` annotations | Answers the brief's "RESTful" ask without a second contract. |
| Workflows | Temporal Go SDK, `temporal server start-dev` | Temporalite is archived; the CLI dev server replaces it. |
| Database | Encore-managed Postgres, queried with sqlc (pgx/v5) | See section 7. |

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
              │ charge activity (retried, idempotency key = bill ID)
       ┌──────┴───────┐
       ▼              ▼
    CHARGED     CHARGE_FAILED
```

- **AddLineItem is a Temporal Update: synchronous request/response.** The API blocks while the workflow's validator and
  handler run, then returns the created line item or a rejection:
  - closed bill: `FAILED_PRECONDITION` (HTTP 409);
  - currency mismatch or sub-minor precision: `INVALID_ARGUMENT` (HTTP 400);
  - no worker available before the deadline: `UNAVAILABLE` (HTTP 503), never a false success.
- **Closing is a Temporal Signal: asynchronous.** The brief asks for signals ("signalling that the end of the month has
  been reached"). The API returns 202 Accepted and the invoice is read with GetBill. Charging is asynchronous anyway, so
  clients already read the bill to see `CHARGED`.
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

- **One currency per bill:** GEL, USD or AED (all with 2 minor digits). Fixed at creation. No FX anywhere.
- **Wire type:** `google.type.Money` (`currency_code`, `units`, `nanos`). It's standard, interoperable and readable as
  JSON. protovalidate restricts `currency_code` to the supported set.
- **Precision:** an amount that is not a whole number of minor units (for example USD 0.005) is rejected with
  `INVALID_ARGUMENT`. Rounding is the caller's business decision, and our totals stay exact.
- **Internal type:** `int64` minor units + currency, in the workflow and in Postgres (`BIGINT`).
  - `float` is rejected: binary rounding errors.
  - `string` decimal is exact but needs decoding everywhere and has no arithmetic.
  - Arbitrary precision is unnecessary: `int64` minor units hold about 92 quadrillion.
- Summation uses an overflow-checked add; overflow fails the Update instead of wrapping.
- Line item amounts must be positive. Credits and adjustments are a later extension.
- Each currency's minor-unit exponent lives in one table; adding a currency is one entry.
- The conversion between `google.type.Money` and minor units also rejects mixed signs between `units` and `nanos`, as
  the type's contract requires.

## 5. Identity and idempotency (Proposed)

- **Workflow ID = `bill/{customer_id}/{period_start}`**, with reuse policy *reject duplicate*. That enforces at most one
  bill per customer per period. A repeated CreateBill returns `ALREADY_EXISTS` (409) with the existing bill ID.
- **Bill ID** is either that workflow ID, URL-safe encoded, or a UUID stored on the bill. To decide in the proto PR.
- **Line items carry a client-supplied `idempotency_key`.** The workflow keeps a set of seen keys, so a retried Update
  returns the original line item instead of adding a duplicate. The Update ID is set to the same key.
- **Periods** are half-open `[period_start, period_end)` in UTC.

## 6. Workflow durability (Proposed)

- When `GetContinueAsNewSuggested()` is set, the workflow continues-as-new with its full state, so a busy bill never
  hits the history limit.
- Workflow code is deterministic: no `time.Now`, no map iteration order in output, and line items kept in a slice.
- Activities:
  - `ProjectBill`: upserts the bill and its new line items into Postgres.
  - `FinaliseBill`: persists the frozen invoice at close.
  - `ChargeBill`: mocked payment provider, retried with backoff, idempotent on bill ID.

## 7. State and storage (Decided)

Temporal is the source of truth for in-flight bills, as the brief asks. Postgres is the permanent record once a bill
closes.

- **While OPEN, the workflow state is authoritative.** Updates mutate it; Temporal's history makes it crash-proof and
  gives one writer per bill with no races.
- **Projection.** After each state change, the `ProjectBill` activity upserts into `bills` and `bills_line_items`.
  - Every state change bumps a monotonic `version`.
  - Upserts use `WHERE bills.version < EXCLUDED.version`, so retried or out-of-order writes never regress a row.
  - Line items are keyed on `(bill_id, idempotency_key)`.
- **At close, `FinaliseBill` writes the frozen invoice before the charge starts.** Closed workflows are deleted after the
  namespace retention period (1 day on the dev server). By then the invoice is already durable in Postgres, so the
  financial record never depends on Temporal retention.
- **Read routing.**
  - Open bills (GetBill, GetCurrentBill, ListBillLineItems) are read with a workflow Query: strongly consistent.
  - Closed bills are read from Postgres, the permanent record.
  - ListBills always reads Postgres. It is eventually consistent for open bills (bounded by projection lag), and the
    README says so.
- **sqlc on Encore's database.**
  - Encore declares and provisions the database and runs migrations.
  - Encore v2's query handle returns its own row types, which satisfy neither sqlc's pgx `DBTX` nor `database/sql`.
    So sqlc (pgx/v5) runs on a `pgxpool` opened from `db.ConnectionString()`.
  - Under `encoretest`, that connection string resolves to each test's isolated database.
  - Those queries aren't traced by Encore, so `otelpgx` adds them to the same OpenTelemetry traces.
- **Tables** (brokerbase naming): `bills`, `bills_line_items`.
- **Queries:**
  - `UpsertBill` (version-guarded)
  - `InsertBillLineItem` (`ON CONFLICT (bill_id, idempotency_key) DO NOTHING`)
  - `FinaliseBill` (status, total, `closed_at`)
  - `MarkBillCharged`
  - `MarkBillChargeFailed`
  - `GetBill`
  - `GetOpenBillForCustomer`
  - `ListBills` (filters + keyset pagination)
  - `ListBillLineItems` (keyset pagination)

## 8. API surface (Proposed; needs approval before any proto is written)

| RPC | REST | Semantics |
| --- | --- | --- |
| `CreateBill` | `POST /v1/customers/{customer_id}/bills` | Starts the workflow. 201, or 409 if a bill exists for the period. |
| `GetBill` | `GET /v1/bills/{bill_id}` | Status, total, line item count, timestamps. |
| `GetCurrentBill` | `GET /v1/customers/{customer_id}/bills:current` | The customer's open bill, so fee producers needn't track bill IDs. 404 if none. |
| `ListBills` | `GET /v1/customers/{customer_id}/bills`, also `GET /v1/bills` | Filters: status, currency, period range. Keyset pagination. |
| `AddLineItem` | `POST /v1/bills/{bill_id}/line-items` | Update; 201, 409 if closed, 400 on currency or precision errors. |
| `ListBillLineItems` | `GET /v1/bills/{bill_id}/line-items` | Paginated, so large bills don't bloat GetBill. |
| `CloseBill` | `POST /v1/bills/{bill_id}:close` | Signal; 202 Accepted. |

Response messages carry no `bool success` fields; errors are Connect codes (brokerbase rule).

## 9. Deliberately out of scope

Omitted to keep the exercise focused. Each would be required before production.

- **Authentication.** Every caller is trusted. Encore v2 gateway middleware plus a `reqctx` field is where service
  identity (mTLS or signed tokens) would be checked and passed downstream.
- **Authorization and tenancy.** Nothing restricts which caller may create bills for, add fees to, or read a given
  customer. Fee producers should be scoped to the fee types they own.
- **Enumerable identifiers.** Bill IDs derived from `customer_id` and period are guessable. Without authorization, any
  caller can read any customer's bill.
- **Audit trail.** Line items don't record which service or user added them. Temporal history holds this only until
  retention expires.
- **Real payment provider, FX, credits and refunds, tax.**

## 10. Repository layout (Proposed)

```text
encore.app.json
gateway/encore.gateway.json        # "api" gateway
proto/                             # buf.yaml, buf.gen.yaml, api/fees/v1/*.proto
gen/go/                            # generated protobuf + connect code
fees/
  encore.service.json              # grpc spec + http /v1 prefix (Vanguard), worker "temporal"
  fees.config.toml                 # default close grace period, Temporal address, task queue
  main.go                          # connect + vanguard mux, encore.Run
  cmd/worker/main.go               # Temporal worker (Encore worker)
  sqlc.yaml
  internal/config/
  internal/handler/                # proto <-> models, no business logic
  internal/service/                # talks to Temporal client and repository
  internal/models/                 # Money, Bill, LineItem, status
  internal/workflow/               # bill workflow, activities
  internal/repository/             # queries/*.sql + generated sqlc code
  migrations/
docs/
```

Brokerbase rules adopted:

- Handlers convert proto to and from `internal/models`; services never see proto.
- Tests are `package x_test` and exercise exported API only.
- GoMock for collaborators. No test-only production code.
- Declaration order per brokerbase's AGENTS.md.
- No `normalize` / `parse` / `map` / `details` names.

## 11. Quality gates (Decided)

- **golangci-lint v2**, config adapted from brokerbase's `.golangci.yml`. Thresholds kept: cyclop 10, gocognit 10,
  nestif 5, lll 120, varnamelen, wsl_v5, testpackage, exhaustive. No `nolint` suppressions to pass.
- **buf lint** (STANDARD + COMMENTS) and **buf breaking** against `main`.
- **govulncheck** and `go vet`.
- **Generated code check**: `buf generate`, `sqlc generate` and `go generate` (mocks) leave no diff.
- **Tests:**
  - Workflow tests with Temporal's `testsuite` and time skipping: timer backstop, close idempotency, late Update
    rejection, continue-as-new, finalise-before-charge ordering.
  - Handler and service tests with GoMock.
  - Repository tests with `encoretest`.
  - An end-to-end test against the dev server.
- **Makefile** targets mirroring brokerbase: `proto`, `proto-lint`, `sqlc`, `lint`, `test`, `mocks`, `run`, `temporal`.
- **GitHub Actions**: proto lint and breaking, golangci-lint, tests, generated-code check.

## 12. Delivery plan

Branches `<type>/<short-description>` off `main`, one PR per milestone, rebase-merged so every conventional commit stays
visible. Every commit builds and passes lint and tests.

1. `docs/architecture-plan`: this document.
2. `chore/scaffold`: Encore v2 app, gateway, Makefile, golangci, buf and sqlc config, CI workflows.
3. `feat/proto-contract`: protos for section 8 (after approval).
4. `feat/money`: Money model, currency table, `google.type.Money` conversion, overflow-checked arithmetic, tests.
5. `feat/bill-workflow`: workflow, Update, Signal, timer, activities, testsuite tests.
6. `feat/bill-storage`: migrations, sqlc queries, projection and finalise activities, tests.
7. `feat/bill-api`: connect handlers, service, read routing, Vanguard REST, error mapping, tests.
8. `docs/readme`: run and test guide, design rationale, Encore v1 vs v2, followed by an AI critical review pass.
