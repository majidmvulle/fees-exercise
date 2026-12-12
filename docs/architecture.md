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
6. Multi-currency: GEL and USD.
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
| Read model | Encore-managed Postgres projection | Listing and filtering bills. Temporal stays the source of truth. |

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
           CLOSED   (items frozen, total fixed)
              │ charge activity (retried, idempotency key = bill ID)
       ┌──────┴───────┐
       ▼              ▼
    CHARGED     CHARGE_FAILED
```

- **AddLineItem is a Temporal Update with a validator.** The caller gets a synchronous accept or reject: a closed bill
  returns `FAILED_PRECONDITION` (HTTP 409), and a currency mismatch returns `INVALID_ARGUMENT` (HTTP 400).
- **Closing is a Temporal Signal** (the brief: "signalling that the end of the month has been reached"). The API returns
  202 Accepted; the invoice is read with GetBill. Charging is asynchronous anyway, so clients already read the bill to
  see `CHARGED`.
- **Backstop timer.** A durable timer at `period_end + grace` closes the bill if no signal arrives, for example when the
  scheduler that should send it has failed. Close is idempotent: the first trigger wins and later ones are no-ops.
- **Grace window** (Proposed: 24h, configurable) lets late-reported usage land before auto-close.
- Before closing, the workflow waits for in-flight Update handlers (`workflow.AllHandlersFinished`) so no accepted item
  is lost.

## 4. Money and currency

- **One currency per bill (Decided).** Fixed at creation; GEL or USD. No FX anywhere.
- **Proposed: `int64` minor units + currency enum.** USD cents and GEL tetri both have 2 decimal places.
  - `float` is rejected: binary rounding errors.
  - `string` decimal is exact but needs parsing everywhere and has no arithmetic.
  - `bigint` / arbitrary precision is unnecessary: `int64` minor units hold about 92 quadrillion dollars.
  - Summation uses an overflow-checked add; overflow fails the Update instead of wrapping.
  - Line item amounts must be positive (Proposed). Credits and adjustments are a later extension.
- The currency's minor-unit exponent lives in one table, so adding a currency like JPY (0 decimals) is a single entry.

## 5. Identity and idempotency (Proposed)

- **Workflow ID = `bill/{customer_id}/{period_start}`**, with reuse policy *reject duplicate*. That enforces at most one
  bill per customer per period. A repeated CreateBill returns `ALREADY_EXISTS` (409) with the existing bill ID.
- **Bill ID** is that workflow ID, URL-safe encoded, or a UUID stored as a search attribute. To decide in the proto PR.
- **Line items carry a client-supplied `idempotency_key`.** The workflow keeps a set of seen keys, so a retried Update
  returns the original line item instead of adding a duplicate. The Update ID is set to the same key.
- **Periods** are half-open `[period_start, period_end)` in UTC.

## 6. Workflow durability (Proposed)

- When `GetContinueAsNewSuggested()` is set, the workflow continues-as-new with its full state, so a busy bill never
  hits the history limit.
- Workflow code is deterministic: no `time.Now`, no map iteration order in output, and line items kept in a slice.
- Activities: `ChargeBill` (mocked payment provider, retried with backoff, idempotent on bill ID) and `ProjectBill`
  (Postgres upsert).

## 7. Read model (Decided: Temporal + Postgres projection)

- **GetBill** reads the workflow with a Query: strongly consistent, and works for closed workflows within retention.
- **ListBills** reads Postgres. Filters: `customer_id`, `status`, `currency`, period range. Cursor pagination.
- **Projection consistency (Proposed):** each state change bumps a monotonic `version`. The `ProjectBill` activity
  upserts with `WHERE bills.version < EXCLUDED.version`, so retried or out-of-order writes never regress a row. The list
  view is eventually consistent; the README says so.
- Tables (brokerbase naming): `bills`, `bills_line_items`.
- **Open:** sqlc against Encore's Postgres handle, or Encore's `db.Query` directly. To check during that milestone.

## 8. API surface (Proposed; needs approval before any proto is written)

| RPC | REST | Semantics |
| --- | --- | --- |
| `CreateBill` | `POST /v1/bills` | Starts the workflow. 201, or 409 if a bill exists for the period. |
| `GetBill` | `GET /v1/bills/{bill_id}` | Workflow Query: status, items, total. |
| `ListBills` | `GET /v1/bills?customer_id=&status=&page_token=` | Postgres projection. |
| `AddLineItem` | `POST /v1/bills/{bill_id}/line-items` | Update; 201, 409 if closed, 400 on currency mismatch. |
| `CloseBill` | `POST /v1/bills/{bill_id}:close` | Signal; 202 Accepted. |

Response messages carry no `bool success` fields; errors are Connect codes (brokerbase rule).

## 9. Repository layout (Proposed)

```text
encore.app.json
gateway/encore.gateway.json        # "api" gateway
proto/                             # buf.yaml, buf.gen.yaml, api/fees/v1/*.proto
gen/go/                            # generated protobuf + connect code
fees/
  encore.service.json              # grpc spec + http /v1 prefix (Vanguard), worker "temporal"
  main.go                          # connect + vanguard mux, encore.Run
  cmd/worker/main.go               # Temporal worker (Encore worker)
  internal/config/
  internal/handler/                # proto <-> models, no business logic
  internal/service/                # talks to Temporal client and repository
  internal/models/                 # Money, Bill, LineItem, status
  internal/workflow/               # bill workflow, activities
  internal/repository/             # projection queries
  migrations/
docs/
```

Brokerbase rules adopted: handlers convert proto to and from `internal/models`, and services never see proto. Tests are
`package x_test` and exercise exported API only. GoMock for collaborators. No test-only production code. Declaration
order per brokerbase's AGENTS.md. No `normalize` / `parse` / `map` / `details` names.

## 10. Quality gates (Decided)

- **golangci-lint v2**, config adapted from brokerbase's `.golangci.yml`. Thresholds kept: cyclop 10, gocognit 10,
  nestif 5, lll 120, varnamelen, wsl_v5, testpackage, exhaustive. No `nolint` suppressions to pass.
- **buf lint** (STANDARD + COMMENTS) and **buf breaking** against `main`.
- **govulncheck** and `go vet`.
- **Generated code check**: `buf generate` and `go generate` (mocks) leave no diff.
- **Tests:**
  - Workflow tests with Temporal's `testsuite` and time skipping (timer backstop, close idempotency, late Update
    rejection, continue-as-new).
  - Handler and service tests with GoMock.
  - Repository tests with `encoretest`.
  - An end-to-end test against the dev server.
- **Makefile** targets mirroring brokerbase: `proto`, `proto-lint`, `lint`, `test`, `mocks`, `run`, `temporal`.
- **GitHub Actions**: proto lint and breaking, golangci-lint, tests, generated-code check.

## 11. Delivery plan

Branches `<type>/<short-description>` off `main`, one PR per milestone, rebase-merged so every conventional commit stays
visible. Every commit builds and passes lint and tests.

1. `docs/architecture-plan`: this document.
2. `chore/scaffold`: Encore v2 app, gateway, Makefile, golangci, buf config, CI workflows.
3. `feat/proto-contract`: protos for section 8 (after approval).
4. `feat/money`: Money model, currency table, overflow-checked arithmetic, tests.
5. `feat/bill-workflow`: workflow, Update, Signal, timer, charge activity, testsuite tests.
6. `feat/bill-api`: connect handlers, service, Vanguard REST, error mapping, tests.
7. `feat/bill-projection`: migrations, projection activity, ListBills, tests.
8. `docs/readme`: run and test guide, design rationale, Encore v1 vs v2, followed by an AI critical review pass.
