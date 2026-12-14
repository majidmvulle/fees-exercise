# Fees API

A Fees API built on [Encore](https://encore.dev) (v2) and [Temporal](https://temporal.io). It opens one bill per customer
per calendar month, accrues fees on it as line items, closes it at the end of the month and charges it. Each bill is one
Temporal workflow. Temporal is the only store of an open bill: it holds the bill and its line items and answers reads
about it. Once the bill is closed and charged, the workflow writes the finished invoice to Postgres, the permanent
record.

- One contract, four transports: gRPC, gRPC-Web, Connect and REST, all from `proto/fees/v1/bill_service.proto`.
- Multi-currency: GEL, USD and OMR (3 decimal places), with exact integer arithmetic. A bill has one currency; a fee in
  another is converted into it when it is added, at a rate recorded on the line item.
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
<http://localhost:8233>. The target also registers the search attributes the bill workflow sets (`CustomerId`,
`CurrencyCode`, `BillStatus`), which listing open bills needs; a Temporal server started another way needs them too.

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

`scripts/try-api.sh` runs every route and error below against the local stack and reports each check. It needs `curl`
and `jq`; with the Temporal CLI it also closes bills by signalling their workflows, since the API closes a bill only
once its month has ended (`--no-temporal` skips that part).

**Open a bill** for a month, in the currency the customer is charged in. Months are calendar months in UTC. The bill
ID is derived from the customer and the month, so a customer has one bill per month: repeating the call returns the
same bill, and asking for the same month in another currency is `ALREADY_EXISTS`. The first call answers
`201 Created` with a `Location` header; a repeat answers `200 OK`. The examples bill the current month, which takes
fees at once:

```bash
MONTH=$(date -u +%Y-%m)
curl -si -X POST http://api.localhost:4000/v1/customers/cust_42/bills -d "{
  \"currencyCode\": \"USD\",
  \"billingMonth\": \"${MONTH}\"
}"
```

Save the ID for the next steps:

```bash
BILL=$(curl -s -X POST http://api.localhost:4000/v1/customers/cust_42/bills -d "{\"currencyCode\": \"USD\", \"billingMonth\": \"${MONTH}\"}" | jq -r .bill.id)
```

A month that has not started yet can be opened, but takes no fees until it starts (`PERIOD_NOT_STARTED`). A month
whose end plus grace period has passed cannot be opened.

**Add fees.** The idempotency key makes a retry safe: sending the same item again returns the original. It can go in the
body as `idempotencyKey`, or in an `Idempotency-Key` header:

```bash
curl -s -X POST "http://api.localhost:4000/v1/bills/${BILL}/line-items" -H 'Idempotency-Key: wire-2026-12-03-001' -d '{
  "description": "International wire fee",
  "amount": {"currencyCode": "USD", "units": "12", "nanos": 500000000}
}'
```

**Add a fee in another currency.** It is converted into the bill's currency at the current rate, rounded half-to-even
to the bill currency's minor unit. The line item keeps both amounts, the rate and when the rate was published:

```bash
curl -s -X POST "http://api.localhost:4000/v1/bills/${BILL}/line-items" -d '{
  "idempotencyKey": "card-fx-2026-12-04-001",
  "description": "Card FX fee",
  "amount": {"currencyCode": "GEL", "units": "10"}
}'
```

```json
{"lineItem":{…,"amount":{"currencyCode":"USD","units":"3","nanos":850000000},
  "originalAmount":{"currencyCode":"GEL","units":"10","nanos":0},"exchangeRate":"0.385487","exchangeRateAt":"…"},"bill":{…}}
```

**Find the open bill** without tracking its ID, as a fee producer would. During a bill's grace period, the new month's
bill wins once it exists:

```bash
curl -s "http://api.localhost:4000/v1/customers/cust_42/bills:current"
```

**Close it.** This sends the Close signal and answers `202 Accepted` once it is delivered, with a `Location` header
pointing at the bill; the bill then freezes its line items and charges the customer. Before the bill's month ends it
fails with `PERIOD_NOT_ENDED`, so the steps below that need a closed bill work once the month is over. Quote the URL:
in zsh, `$BILL:c` would be read as a modifier.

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
| starts with `flaky_` | fails transiently on every attempt: the charge keeps retrying and stays `CHARGE_STATUS_PENDING` |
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
| `internal/money` | conversion to and from minor units per currency, precision and sign rules, overflow-checked sums; currency conversion with half-even rounding, including ties and OMR's three decimals |
| `internal/client/openerapi` | the ExchangeRate-API client against a fake endpoint: exact decimal rates (exponents written out), unsupported currencies, endpoint and server errors, an unreachable endpoint |
| `internal/exchange` | the rate provider over a mocked client: caching until the endpoint's next update, vendor errors mapped to "unsupported pair" or "unavailable"; choosing the provider from config |
| `internal/workflow` | the bill workflow: closing on the signal or the timer, fees before the month and after the close rejected, conversion of fees in another currency, repeated and reused idempotency keys (a retry needs no new rate), a failed conversion leaving no trace, a Close signal never lost, a close during an in-flight add, overlapping adds with the same key or at the line item limit, the paged line item Query, storing the finished bill until it succeeds, each store attempt traced, declines and charges retried until the provider answers; replaying recorded histories (closes by signal and timer, a decline, converted fees and failed conversions, a close mid-conversion, a store retried), so an unversioned change fails; the client's use of Temporal (Update-with-Start, Queries, visibility listing and its memo) |
| `internal/repository` | the SQL against real Postgres: storing a finished bill all or nothing, idempotently, and refusing an unfinished one; pagination and page tokens, including bills that share a period start; the schema's state rules refusing inconsistent bills, a final charge outcome never overwritten, and the append-only event log |
| `internal/handler` | the API with mocked workflow and storage: billing months, idempotent and conflicting creates, reads from the workflow or Postgres and the hand-over between them, the current bill, listing running then stored bills, every error mapping |
| `internal/server` | the transports: every REST route and its status code (201 with `Location`, 202 with `Location`), the `Idempotency-Key` header, the Connect protocol, request validation, error codes to HTTP statuses, REST error bodies without empty fields |
| `internal/payment` | the fake provider's rules; choosing the provider from config |

`make check` runs what CI runs: `go mod tidy`, build, buf lint and format, golangci-lint, govulncheck, the tests,
and a check that generated code matches its sources. CI also runs `make proto-breaking` on pull requests, which
compares the contract with `main`. `make help` lists every target. Before changing the code, read
[AGENTS.md](AGENTS.md): the rules for workflow changes, migrations, mocks and lint are there.

## Configuration

`fees.config.toml` holds the service's settings, read through Encore's config:

| Setting | Default | Meaning |
| --- | --- | --- |
| `default_close_grace_period` | `24h` | how long after the period ends the timer closes an unclosed bill, when CreateBill sets none |
| `max_line_items` | `2500` | most line items one bill accepts, so its history stays within Temporal's limit; a bill is also capped at about 1.5 MB of line items, so the invoice fits one Temporal payload when it is stored |
| `workflow_timeout` | `10s` | longest the API waits for a workflow before answering UNAVAILABLE |
| `temporal.host_port`, `temporal.namespace`, `temporal.task_queue` | `localhost:7233`, `default`, `bills` | where the workflows run |
| `exchange_rates.provider` | `openerapi` | which exchange-rate provider to use |
| `exchange_rates.openerapi.base_url` | `https://open.er-api.com/v6` | the `openerapi` provider's endpoint |
| `exchange_rates.openerapi.request_timeout` | `3s` | longest one rate request may take |
| `payments.provider` | `fake` | which payment provider charges closed bills |

A bill keeps the grace period and limits it was created with, so changing them never alters a bill in progress.

**Providers are swappable.** Exchange rates and payments sit behind a `provider` setting. Each vendor has a thin
client under `internal/client/<vendor>` that only speaks its API, and an adapter in `internal/exchange` or
`internal/payment` that turns it into what the workflow needs: caching, and what a failure means to a bill. Adding a
vendor is a client, an adapter and one case in that package's `New`. An unknown provider name, or a missing setting,
stops the worker at startup.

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
     │     reads:  Query / visibility, then Postgres   │
     └──────────┬─────────────────────────┬────────────┘
                │                         │
                ▼                         ▼
        Temporal (bill-<id>)          Postgres
                │                         ▲
                ▼                         │
      worker (cmd/worker) ── activities ──┘
         convert amount, charge, store the finished bill
                │                    │
                ▼                    ▼
         exchange rates      payment provider (fake)
```

**Temporal terms used below.** A *workflow* is durable code whose state survives crashes; each bill is one. An
*Update* is a request to a running workflow that waits for its answer; a *validator* can reject it before anything
happens. A *Signal* is a one-way message that doesn't wait. *Update-with-Start* starts the workflow if needed and sends
an Update in one call. An *activity* is a step with side effects (here, Postgres and payments) that Temporal retries.
A *Query* reads a running workflow's state. *Visibility* is Temporal's index of workflows, searchable by *search
attributes* the workflow sets.

**Temporal holds open bills, Postgres finished ones.** The workflow validates and orders every change, closes the bill
and runs the charge, and its history is where an accepted fee is durably kept. GetBill and ListBillLineItems on an open
bill are Queries; ListBills finds open bills through visibility. When the charge has an outcome, one activity writes
the invoice, its line items and its lifecycle events to Postgres in one transaction, and the workflow completes. From
then on every read comes from Postgres, which remains the record after Temporal deletes the finished workflow.

**A bill's life.**

1. `CreateBill` turns the billing month into a UTC period and starts the workflow with Update-with-Start, which answers
   with the bill and whether this call created it.
2. `AddLineItem` is an Update. Its validator rejects a closed bill, a month not yet started or a bad amount before
   anything is written. A fee in another currency is converted by an activity, so the rate is recorded in the
   workflow's history and a replay reuses it. The Update handler then adds the item to the workflow's state; it is
   durable once the Update completes.
3. `CloseBill` sends the Close signal, once the month has ended. A timer at period end plus the grace period sends the same close if no signal
   arrives; whichever comes first wins. The workflow waits for adds already in flight and freezes the line items.
4. The workflow charges the bill. The bill stays CLOSED; `charge_status` reports the payment separately.
5. The workflow stores the finished bill in Postgres and completes. The store retries without limit, since the bill
   has been charged and Postgres is its lasting record; each attempt is traced, and failures past the first minute are
   logged as warnings, so a bill that can't be stored is noticed rather than lost.

**Idempotency.**

- The bill ID is a UUIDv5 of the customer and the month's start. A repeated CreateBill reaches the same workflow and
  returns the same bill; a conflicting one (different currency or grace period) is `ALREADY_EXISTS`.
- Line items carry a client idempotency key, in the body or the `Idempotency-Key` header. A retry returns the original
  without fetching a new rate, even after the bill has closed; the same key for a different item is `ALREADY_EXISTS`.
  A retry must go to the same bill ID as the first attempt: keys are unique per bill.
- The charge is passed the whole bill; a real provider would use the bill ID as its idempotency key.

**Money.** `google.type.Money` on the wire and in workflow state; `int64` minor units for arithmetic, with overflow
checks, and in Postgres. An amount finer than its currency's minor unit (USD 0.005, OMR 1.2345) is rejected rather than
rounded: rounding a fee is the caller's business decision.

**Currency conversion.** Rates come from [ExchangeRate-API](https://www.exchangerate-api.com)'s free open endpoint,
which needs no key and publishes once a day; the worker keeps each currency's rates until the next publication, as the
endpoint asks. A rate is handled as an exact decimal (`big.Rat`), never a float, and each converted line item is
rounded half-to-even once, so the bill's total is the exact sum of its line items. The line item stores the amount as
submitted, the rate and its publication time, so every conversion can be audited. A currency the provider doesn't
quote, or a fee that rounds to zero in the bill's currency, is `INVALID_LINE_ITEM`; a provider that can't be reached
is `UNAVAILABLE` with `EXCHANGE_RATE_UNAVAILABLE`, and the fee is not added.

**State in Postgres.** The workflow drives the state machine and stores only finished bills, and the schema refuses
any row it could not produce: an open bill has no close or charge yet, a closed one has a close reason, a close time and a charge status, and a charge outcome
(`succeeded`, `failed`) has a completion time and is never overwritten. Each stored bill comes with its transitions in
`bills_events` (`opened`, `closed`, and `charge_succeeded` or `charge_failed`), each with a snapshot of the bill at
that moment and when it happened; triggers refuse updates and deletes, so the log is append-only.

**Errors.** A request that breaks a rule in the contract (an unsupported currency, a malformed `billingMonth`, a
missing idempotency key) is rejected before any handler runs, with `INVALID_ARGUMENT` (HTTP 400) and a
`buf.validate.Violations` detail listing every broken rule: its field, rule ID and message. Every other error has a
Connect code and a `google.rpc.ErrorInfo` with a stable reason (`BILL_CLOSED`,
`BILL_EXISTS`, `PERIOD_NOT_STARTED`, `IDEMPOTENCY_KEY_REUSED`, `EXCHANGE_RATE_UNAVAILABLE`, …) that clients branch on. A workflow that doesn't
answer in time, usually because no worker is running, is `UNAVAILABLE`: a fee is never acknowledged unless the
workflow has accepted it. REST error bodies leave out empty fields; successful responses show every field, empty or not. The full table
is in [docs/architecture.md, section 4](docs/architecture.md#errors).

**When the workflow is gone.** Temporal deletes a finished workflow after its retention period (a day on the dev
server). A workflow completes only after its bill is stored, so the API then answers from Postgres: a retry of a fee
the bill holds returns the stored line item, a new fee is `BILL_CLOSED`, closing it again succeeds, and CreateBill
returns the bill rather than opening it again.

## Trade-offs and known edges

- **ListBills lags a little for open bills.** Visibility is eventually consistent: a bill created a moment ago may
  not be listed yet, and one stored a moment ago may be listed twice, once as running and once from Postgres. GetBill
  and `bills:current` ask the workflow directly and are always current.
- **Reading an open bill needs a worker**, since a worker answers Queries. Without one, GetBill on an open bill is
  `UNAVAILABLE`, as adding a fee is. Postgres being down affects only reads of finished bills and the store at close,
  which retries until it is back.
- **One bill per customer per month, in one currency.** A customer charged in two currencies would need two
  customer IDs. `bills:current` returns the bill accepting fees now, including last month's bill during its grace
  period, and picks the newer month when both do.
- **A converted fee uses the day's published rate**, not a rate at the moment of the transaction, and the free
  endpoint is rate-limited and offers no SLA. A real deployment would use a paid feed, or rates the bank sets.
- **A bill's line items are capped** by count (`max_line_items`, 2,500) and by size (about 1.5 MB). A bill runs as one
  workflow without continue-as-new, so the count keeps its history under Temporal's 51,200-event limit (an add costs
  about 7 events, 13 with a conversion), and the size keeps the invoice within one 2 MB payload when it is stored.
- **Workflow changes must replay old histories.** Bills run for a month, so a change that makes the workflow decide
  differently goes behind `workflow.GetVersion`. A replay test runs recorded histories through the current code and
  fails if a change isn't versioned. Every limit is written into a bill's workflow input when it is created, and the
  data converter ignores fields it doesn't know, so an older worker still reads the bills of a newer one.
- **Temporal is traced through Encore.** The API's and the worker's Temporal clients record spans for workflows,
  Updates, Queries, signals and activities through Encore's tracer, so a request's trace continues into the worker, and
  the SDK's metrics go to Encore's meter. Alerting on them (on failed `StoreBill` attempts, say) is the deployment's to
  set up.
- **A charge is retried until the provider answers.** Only a decline marks the bill FAILED; a timeout or outage
  leaves the outcome unknown, so the charge keeps retrying, backing off to once a minute, and the bill shows its
  charge as PENDING meanwhile. The bill ID is the provider's idempotency key, so a retry never charges twice. A
  provider that never answers keeps the bill's workflow open. A zero-total bill isn't sent to the provider: its charge
  is SUCCEEDED at once.
- **REST status codes are set by a small middleware.** Vanguard maps the gRPC contract and answers every success with
  200; the middleware turns a create that created something into 201 with `Location` and a close into 202 with
  `Location`. gRPC and Connect clients see their protocols' own success codes.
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

Authentication, authorisation and tenancy, a record of who added a fee, a real payment provider, a paid FX feed or
bank-set rates, credits and refunds, and tax. [docs/architecture.md, section 11](docs/architecture.md#11-deliberately-out-of-scope) explains what
each would take.
