# AGENTS.md

Instructions for coding agents working in this repository. [README.md](README.md) explains how to run and use the
service; [docs/architecture.md](docs/architecture.md) records the design and the reasons for it. Read the relevant
section there before changing behaviour.

## Commands

| Task | Command |
| --- | --- |
| Everything CI checks | `make check` (tidy, build, proto lint, lint, vulnerabilities, tests, generated code) |
| List every target | `make help` |
| Tests | `make test` (`encore test go test -race -count=1 ./...`) |
| One package's tests | `encore test go test -race -count=1 ./internal/repository/` |
| Workflow tests only (no Encore, no Postgres) | `go test -race -count=1 ./internal/workflow/` |
| Lint | `make lint`; `make lint-fix` applies automatic fixes |
| Regenerate protobuf code and mocks | `make generate` |
| Breaking-change check on the protos | `make proto-breaking` (CI runs it on pull requests) |
| Run locally | `make temporal` in one terminal, `make run` in another |

Repository tests need Docker, because Encore starts Postgres for them. Run `make check` before every commit you
intend to push; it must pass.

## Checks

`make check` runs, in order:

- `tidy`: `go mod tidy` must leave `go.mod` and `go.sum` unchanged;
- `build`: every package compiles;
- `proto-lint`: `buf lint` (STANDARD and COMMENTS) and `buf format`;
- `lint`: golangci-lint v2.16.0, pinned in the `Makefile` and in CI;
- `vuln`: govulncheck;
- `test`: every test, with the race detector, through `encore test`;
- `generated-check`: `make generate` leaves `gen`, `third_party` and the mocks unchanged.

CI (`.github/workflows`) runs on every pull request and on pushes to `main`:

- `go.yaml`: Lint (the `go mod tidy` check and golangci-lint), Test (`make build`, then installs the Encore CLI and
  fails if its version differs from `sdk.encore.dev/v2` in `go.mod`, then `make test`), and Vulnerabilities
  (`make vuln`).
- `proto.yaml`: Lint and breaking changes (`make proto-lint`; on pull requests also `make proto-breaking` against
  `main`, skipped when the pull request has the `breaking-change` label or `main` has no `buf.yaml`), and Generated
  code is current (`make generated-check`).

## Layout

- `proto/fees/v1`: the public contract (`BillService`, `Bill`, custom options in `options.proto`).
- `proto/fees/workflow/v1`, `proto/fees/storage/v1`: internal messages for the workflow and page tokens.
- `gen/go`: generated code. Never edit it by hand; change the proto and run `make generate`.
- `cmd/server`: the Encore service serving gRPC, Connect and REST. `cmd/worker`: the Temporal worker.
- `internal/handler`: RPC handlers. `internal/workflow`: the bill workflow, activities and Temporal client.
- `internal/repository`: Postgres access; migrations in `internal/repository/migrations`.
- `internal/money`: exact money arithmetic and conversion.
- `internal/client/<vendor>`: thin vendor API clients. `internal/exchange`, `internal/payment`: the providers built on
  them, chosen by the `provider` settings in `fees.config.toml`. A new vendor is a client, an adapter and a case in
  the package's `New`.
- `internal/config`, `internal/server`: configuration and transport wiring.
- `third_party/proto`: the googleapis and protovalidate files the contract imports, exported by `make proto-deps` at
  the versions in `buf.lock`. Never edit them by hand.
- At the root: `encore.app.json` (the app; proto import root `third_party/proto`), `encore.service.json` (the fees
  service, pointing Encore at `cmd/server`, and its `temporal` worker), `encore.gateway.json` (the `api` gateway),
  `fees.config.toml` (the service's settings), and `buf.yaml` and `buf.gen.yaml` (the buf module at `proto`,
  generating into `gen/go`).

## Conventions

**Types and interfaces**
- Protobuf messages are the domain types everywhere: handlers, workflow, activities and repository. Don't add parallel
  Go structs for the same data.
- Interfaces are private and declared by the package that consumes them, not by the one that implements them.
  The exception is a provider factory's return type (`exchange.Provider`, `payment.Provider`).
- Currency codes are strings, checked against the table in `internal/money`. Amounts are exact; never use floats
  for money. `internal/money` is the one helper layer over the protos, because `google.type.Money` has no arithmetic.

**Code**
- Declaration order in each file: constants, variables, interfaces and types, constructors, public functions and
  methods, private methods, private functions.
- Names say what they do: no vague `normalize`, `parse`, `map` or `details`.

**Contract**
- Changes to `proto/fees/v1` must pass `make proto-breaking`. Add fields; don't renumber, rename or retype them.
- Validation lives in protovalidate annotations where it can. Adding a currency means its entry in
  `internal/money` plus the three lists in `bill_service.proto` (two `in` rules, one `currency_supported`).
- Errors carry a `google.rpc.ErrorInfo` detail whose reason is part of the contract (`internal/handler/errors.go`).
  Add a reason there rather than putting meaning in messages; clients branch on reasons, never on messages.

**SQL**
- SQL is written in lowercase.
- Migrations are sequential and zero-padded (`000003_add_something.up.sql` and its `.down.sql`). Never edit a
  migration that has been merged; add a new one.

**Workflow**
- Workflow code must be deterministic: no `time.Now`, no goroutines outside `workflow.Go`, no ranging over maps
  where the order affects behaviour, no I/O. Side effects go in activities.
- Bills run for a month or more. A change that makes the workflow decide differently on an existing history goes
  behind `workflow.GetVersion`. `TestBillWorkflow_ReplaysRecordedHistories` replays
  `internal/workflow/testdata/histories` and fails if an unversioned change alters a path one of those histories
  takes; a path none of them takes isn't checked. Don't regenerate those files to make it pass. When adding a
  history, export it with `temporal workflow show --output json` and replace the worker identity and the sticky task
  queue's host name with placeholders.
- AddLineItem's validator doesn't run on replay; its handler does. A rule about the request alone goes in
  `checkRequest`, which only the validator calls. `checkLineItem` and `lineItemSizeBound` run on replay, so changing
  them needs `GetVersion`.
- Every Temporal client, worker and replayer uses `workflow.DataConverter()`, which ignores unknown ProtoJSON fields.
  Add fields to workflow messages; don't rename them.

**Tests**
- Tests live in the `_test` package (`testpackage` lint) and exercise the exported API only. There is no test-only
  production code: tests fake the external boundary instead.
- Workflow tests use Temporal's `testsuite`, with time skipping for timers. Repository tests use `encoretest`'s
  per-test database. Server tests go over REST and the Connect protocol. The README's "Test it" table lists what each
  package's tests cover.
- End to end is run by hand against the dev server, following the README's walkthrough. It isn't automated: it needs
  a running Temporal server and worker, which `encore test` doesn't start.
- Mocks are GoMock, generated by the `//go:generate` lines into `mocks_*_test.go` in the `_test` package. Run
  `make generate` after changing a mocked interface.
- A bug fix comes with a test that fails without the fix. If the bug can't be reproduced in a test, say so in the
  pull request.

**Lint**
- golangci-lint is strict (`.golangci.yml`): cyclop 10, gocognit 10, nestif 5, lll 120, plus varnamelen, wsl_v5,
  testpackage and exhaustive. Test files are linted too, and are exempt from cyclop. Fix the code rather than
  relaxing the config.
- `//nolint` only with the linter named and a reason after `//`, as in the existing uses. `nolintlint` checks both.

## Git and pull requests

- Conventional commits (`feat:`, `fix:`, `docs:`, `test:`, `chore:`, with a scope where it helps).
- One branch and one pull request per piece of work, off `main`. Every commit must build on its own.
- Pull request descriptions say what changed, why, and how it was verified, including anything not verified.
- The repository is public. Don't commit personal data or machine-specific values such as host names, user names,
  e-mail addresses or local paths, in code, test data or commit messages.
