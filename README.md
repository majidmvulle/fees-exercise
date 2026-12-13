# Fees API

A Fees API built on [Encore](https://encore.dev) (v2) and [Temporal](https://temporal.io). It opens one bill per customer
per currency per billing period, accrues fees on it as line items, closes it at the end of the period and charges it.
Each bill is one Temporal workflow, and Temporal is the store that decides the bill's state; Postgres keeps a copy that
is never behind what a client has been told.

- One contract, four transports: gRPC, gRPC-Web, Connect and REST, all from `proto/fees/v1/bill_service.proto`.
- Multi-currency: GEL, USD and OMR (3 decimal places), with exact integer arithmetic and no FX.
- Closing is a Temporal Signal; a durable timer closes the bill anyway if the signal never comes.
- Adding a fee is a Temporal Update: the caller learns at once whether it was accepted, and a retry never adds it twice.

The design, with the alternatives considered, is in [docs/architecture.md](docs/architecture.md). The conventions for
changing the code, for people and coding agents alike, are in [AGENTS.md](AGENTS.md). This README covers running it,
trying it, testing it, and the main decisions.

## Contents

- [Run it](#run-it)
- [Try it](#try-it)
- [Test it](#test-it)
- [Configuration](#configuration)
- [How it works](#how-it-works)
- [Trade-offs and known edges](#trade-offs-and-known-edges)
- [Why Encore v2](#why-encore-v2)
- [Out of scope](#out-of-scope)

## Run it

You need:

| Tool | Version | Why |
| --- | --- | --- |
| Go | 1.27.4 or later | `go.mod` pins the toolchain; Go downloads it if yours is older |
| Encore CLI | 2.0.6, matching `sdk.encore.dev/v2` in `go.mod` | runs the app and its tests |
| Docker | running | Encore starts Postgres in it, for `encore run` and `encore test` |
| Temporal CLI | 1.x | the local Temporal dev server |

On macOS:

```bash
brew install encoredev/tap/encore temporal
```

Start Temporal in one terminal. It keeps its state in `.temporal/`, so bills survive a restart; the web UI is at
<http://localhost:8233>.

```bash
make temporal
```

Start the app in another. Encore builds the API and the Temporal worker, starts Postgres, applies the migrations and
serves everything through the `api` gateway at <http://api.localhost:4000>.

```bash
make run
```

The worker connects to Temporal when it starts, so start Temporal first. If port 4000 is taken, Encore uses the next free
port and prints it.

## Try it

The examples use REST. Every response field is shown in ProtoJSON, so amounts are `google.type.Money`: whole `units`
plus `nanos` (billionths).

**Open a bill** for this month. The bill ID is derived from the customer, currency and period start, so repeating the
call returns the same bill.

```bash
curl -s -X POST http://api.localhost:4000/v1/customers/cust_42/bills -d '{
  "currencyCode": "USD",
  "periodStartAt": "2026-12-01T00:00:00Z",
  "periodEndAt": "2027-01-01T00:00:00Z"
}'
```

Save the ID for the next steps:

```bash
BILL=$(curl -s -X POST http://api.localhost:4000/v1/customers/cust_42/bills -d '{"currencyCode": "USD", "periodStartAt": "2026-12-01T00:00:00Z", "periodEndAt": "2027-01-01T00:00:00Z"}' | jq -r .bill.id)
```

**Add fees.** The `idempotencyKey` makes a retry safe: sending the same item again returns the original.

```bash
curl -s -X POST "http://api.localhost:4000/v1/bills/${BILL}/line-items" -d '{
  "idempotencyKey": "wire-2026-12-03-001",
  "description": "International wire fee",
  "amount": {"currencyCode": "USD", "units": "12", "nanos": 500000000}
}'
```

**Find the open bill** without tracking its ID, as a fee producer would:

```bash
curl -s "http://api.localhost:4000/v1/customers/cust_42/bills:current?currency_code=USD"
```

**Close it.** This sends the Close signal and returns once it is delivered; the bill then freezes its line items and
charges the customer. Quote the URL: in zsh, `$BILL:c` would be read as a modifier.

```bash
curl -s -X POST "http://api.localhost:4000/v1/bills/${BILL}:close" -d '{}'
```

**Read the invoice**: the bill with its total and charge status, then its line items. Closing is asynchronous, so a
read in the same instant can still show `BILL_STATUS_OPEN`; a moment later the bill is `BILL_STATUS_CLOSED` with its
charge outcome.

```bash
curl -s "http://api.localhost:4000/v1/bills/${BILL}"
curl -s "http://api.localhost:4000/v1/bills/${BILL}/line-items"
```

**Query bills** by status or currency, for one customer or for all, newest period first:

```bash
curl -s "http://api.localhost:4000/v1/customers/cust_42/bills?status=BILL_STATUS_CLOSED"
curl -s "http://api.localhost:4000/v1/bills?status=BILL_STATUS_OPEN&currency_code=USD"
```

**See a rejection.** A fee for a closed bill fails with `FAILED_PRECONDITION` and the reason `BILL_CLOSED`:

```bash
curl -s -X POST "http://api.localhost:4000/v1/bills/${BILL}/line-items" -d '{
  "idempotencyKey": "late-1",
  "description": "Too late",
  "amount": {"currencyCode": "USD", "units": "1"}
}'
```

```json
{"code":9,"message":"the bill is closed","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"BILL_CLOSED","domain":"fees.majidmvulle","metadata":{…}}]}
```

**Charge outcomes.** The payment provider is a fake, steered by the customer ID:

| Customer ID | Charge |
| --- | --- |
| starts with `decline_` | declined: `CHARGE_STATUS_FAILED` at once |
| starts with `flaky_` | fails transiently on every attempt: retried for `charge_retry_window` (2 minutes), then `CHARGE_STATUS_FAILED` |
| anything else | `CHARGE_STATUS_SUCCEEDED` |

Watch a bill's workflow, its Update, Signal and activity retries, in the Temporal UI at <http://localhost:8233>; the
workflow ID is `bill-<bill ID>`.

**Other transports.** The same API answers gRPC and Connect on the same gateway. The gateway doesn't expose gRPC
reflection, so point the client at the protos:

```bash
grpcurl -plaintext -import-path proto -import-path third_party/proto -proto fees/v1/bill_service.proto \
  -d "{\"bill_id\": \"${BILL}\"}" api.localhost:4000 fees.v1.BillService/GetBill
```

```bash
curl -s -X POST http://api.localhost:4000/fees.v1.BillService/GetBill \
  -H 'Content-Type: application/json' -d "{\"billId\": \"${BILL}\"}"
```

## Test it

```bash
make test
```

Runs every test with the race detector, through `encore test`, which gives each repository test its own Postgres in
Docker. Temporal is not needed: workflow tests use Temporal's test environment, with time skipping for the timer.

| Package | What the tests cover |
| --- | --- |
| `internal/money` | conversion to and from minor units per currency, precision and sign rules, overflow-checked sums |
| `internal/workflow` | the bill workflow: closing on the signal or the timer, late and invalid adds rejected, repeated and reused idempotency keys, a failed save leaving no trace, declines and the retry window, continue-as-new; replaying recorded histories, so an unversioned change to the workflow fails; the client's use of Temporal |
| `internal/repository` | the SQL against real Postgres: upserts replacing orphans, the total's guard, finalising, pagination and page tokens |
| `internal/handler` | the API with mocked workflow and storage: idempotent and conflicting creates, missing-workflow fallbacks, every error mapping |
| `internal/server` | the transports: every REST route, the Connect protocol, request validation, error codes to HTTP statuses |
| `internal/payment` | the fake provider's rules |

`make check` runs what CI runs: `go mod tidy`, build, buf lint and format, golangci-lint, govulncheck, the tests,
and a check that generated code matches its sources. CI also runs `make proto-breaking` on pull requests, which
compares the contract with `main`. `make help` lists every target. Before changing the code, read
[AGENTS.md](AGENTS.md): the rules for workflow changes, migrations, mocks and lint are there.

## Configuration

`fees.config.toml` holds the service's settings, read through Encore's config:

| Setting | Default | Meaning |
| --- | --- | --- |
| `default_close_grace_period` | `24h` | how long after the period ends the timer closes an unclosed bill, when CreateBill sets none |
| `max_line_items` | `5000` | most line items one bill accepts; a bill is also capped at about 1.5 MB of line items, so its state fits a Temporal payload |
| `charge_retry_window` | `2m` | how long a failing charge is retried before the bill is marked FAILED; short for demos |
| `workflow_timeout` | `10s` | longest the API waits for a workflow before answering UNAVAILABLE |
| `temporal.host_port`, `temporal.namespace`, `temporal.task_queue` | `localhost:7233`, `default`, `bills` | where the workflows run |

A bill keeps the grace period and limits it was created with, so changing them never alters a bill in progress.

## How it works

```text
            Fee producers, billing scheduler
                          │  gRPC · Connect · REST
                          ▼
                   Encore "api" gateway
                          │
     ┌────────── fees service (cmd/server) ───────────┐
     │  validation → handler                           │
     │     writes: Update-with-Start, Update, Signal   │
     │     reads:  Postgres                            │
     └──────────┬─────────────────────────┬────────────┘
                │                         │
                ▼                         ▼
        Temporal (bill-<id>)          Postgres
                │                         ▲
                ▼                         │
      worker (cmd/worker) ── activities ──┘
         record bill, record line item, finalise, charge
```

**Temporal terms used below.** A *workflow* is durable code whose state survives crashes; each bill is one. An
*Update* is a request to a running workflow that waits for its answer; a *validator* can reject it before anything
happens. A *Signal* is a one-way message that doesn't wait. *Update-with-Start* starts the workflow if needed and sends
an Update in one call. An *activity* is a step with side effects (here, Postgres and payments) that Temporal retries.
*Continue-as-new* restarts a long-running workflow with its state carried over, so its history stays small.

**Temporal decides, Postgres mirrors.** The workflow validates and orders every change, closes the bill and runs the
charge. Each change is written to Postgres by an activity before the client is answered, so reads come straight from
Postgres with no lag, and Postgres remains the record after Temporal deletes a finished workflow.

**A bill's life.**

1. `CreateBill` starts the workflow with Update-with-Start and waits until the bill is stored.
2. `AddLineItem` is an Update. Its validator rejects a closed bill or a bad amount before anything is written; the
   workflow's Update handler saves the item and the new total in one transaction, then adds it to the workflow's state.
3. `CloseBill` sends the Close signal. A timer at period end plus the grace period sends the same close if no signal
   arrives; whichever comes first wins. The workflow waits for adds already in flight, freezes the line items and
   stores the final invoice.
4. The workflow charges the bill. The bill stays CLOSED; `charge_status` reports the payment separately.

**Idempotency.**

- The bill ID is a UUIDv5 of the customer, currency and period start. A repeated CreateBill reaches the same workflow
  and returns the same bill; a conflicting one (different period end or grace period) is `ALREADY_EXISTS`.
- Line items carry a client `idempotencyKey`. A retry returns the original; the same key for a different item is
  `ALREADY_EXISTS`.
- The charge is passed the whole bill; a real provider would use the bill ID as its idempotency key.

**Money.** `google.type.Money` on the wire and in workflow state; `int64` minor units for arithmetic, with overflow
checks, and in Postgres. An amount finer than the currency's minor unit (USD 0.005, OMR 1.2345) is rejected rather than
rounded: rounding is the caller's business decision.

**Errors.** Each one has a Connect code and a `google.rpc.ErrorInfo` with a stable reason (`BILL_CLOSED`,
`BILL_EXISTS`, `IDEMPOTENCY_KEY_REUSED`, `TOO_MANY_LINE_ITEMS`, …) that clients branch on. A workflow that doesn't
answer in time, usually because no worker is running, is `UNAVAILABLE`: a fee is never acknowledged unless it is
stored. The full table is in [docs/architecture.md, section 8](docs/architecture.md#errors-decided).

**When the workflow is gone.** Temporal deletes a finished workflow after its retention period (a day on the dev
server). The API then answers from Postgres: a fee for that bill is `BILL_CLOSED`, closing it again succeeds, and
CreateBill returns it rather than opening it again.

## Trade-offs and known edges

- **Every fee costs a Postgres transaction before it is acknowledged.** That is the price of reads that are never
  behind. Adds to one bill are recorded one at a time, so a single bill's throughput is bounded by that round trip.
  Adds fail with `UNAVAILABLE` while Postgres is down, by design; reads fail with `INTERNAL`; closing and charging
  retry until Postgres is back.
- **Orphan rows before close.** If a line item is saved but the reply to the workflow is lost and the client never
  retries, Postgres holds an item the workflow doesn't. It can show in reads and in the running total until the bill
  closes; closing stores the workflow's total and deletes every item the workflow doesn't have, so the invoice always
  matches the workflow. A late write after the close is refused.
- **Overlapping periods are allowed.** Nothing stops two bills in one currency from covering the same days; the
  caller that creates bills owns that rule. `bills:current` returns the bill accepting fees now, including last
  period's bill during its grace period, and picks the latest period start when several do.
- **A bill's line items are capped** by count (`max_line_items`) and by size (about 1.5 MB), so its state stays
  within Temporal's payload limit when the workflow continues as new.
- **Workflow changes must replay old histories.** Bills run for a month, so a change that makes the workflow decide
  differently goes behind `workflow.GetVersion`. A replay test runs recorded histories through the current code and
  fails if a change isn't versioned.
- **A charge still failing when its retry window ends is marked FAILED**, though with a real provider the last
  attempt might have gone through. FAILED is final here: reconciling with the provider, retrying later and skipping
  zero-total bills are left to a real integration.
- **A steady stream of adds to one bill can hold off continue-as-new**, because the workflow waits for adds in
  flight first. See [docs/architecture.md, section 6](docs/architecture.md#6-workflow-durability-decided).
- **Successful REST calls always return 200**, including creates: Vanguard maps the gRPC contract, which has no 201.
- **A closed bill is `FAILED_PRECONDITION`, which REST reports as 400**, following the standard gRPC-to-HTTP mapping,
  not 409.

## Why Encore v2

The brief links Encore's v1 documentation. This project uses v2 (`sdk.encore.dev/v2`), the current release, because
three things the design rests on are first-class there:

| Need | Encore v2 | Encore v1 (`encore.dev`) |
| --- | --- | --- |
| One protobuf contract for gRPC, Connect and REST | a `grpc` API spec in `encore.service.json`: Encore serves the contract and the gateway routes gRPC to it | APIs are Go functions marked `//encore:api`; serving gRPC would mean a raw endpoint and doing the routing by hand |
| A Temporal worker beside the API | declared as a `workers` entry, built and run by `encore run` as its own process | started from the service's initialisation, inside the API process |
| Typed config | `config.New[T]` reading TOML next to the service manifest | `config.Load[T]` reading CUE files |

v2 also describes services in JSON manifests rather than code annotations, so the service is ordinary Go: `main` builds
an `http.Handler` and passes it to `encore.Run`, and nothing in the code needs Encore's compiler to make sense. Postgres,
migrations, tracing and `encore test` exist in both.

## Out of scope

Authentication, authorisation and tenancy, an audit trail of who added a fee, a real payment provider, FX, credits and
refunds, and tax. [docs/architecture.md, section 9](docs/architecture.md#9-deliberately-out-of-scope) explains what
each would take.
