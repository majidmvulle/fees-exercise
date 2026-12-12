module github.com/majidmvulle/fees-exercise

go 1.27.4

toolchain go1.27.5

require (
	connectrpc.com/grpchealth v1.5.0
	sdk.encore.dev/v2 v2.0.6
)

require (
	connectrpc.com/connect v1.21.1 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/go-logr/logr v1.4.4 // indirect
	github.com/go-logr/stdr v1.2.2 // indirect
	go.opentelemetry.io/auto/sdk v1.2.1 // indirect
	go.opentelemetry.io/otel v1.46.0 // indirect
	go.opentelemetry.io/otel/metric v1.46.0 // indirect
	go.opentelemetry.io/otel/trace v1.46.0 // indirect
	go.uber.org/mock v0.6.0 // indirect
	golang.org/x/mod v0.44.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
	golang.org/x/telemetry v0.0.0-20261209163622-71384a4e5764 // indirect
	golang.org/x/tools v0.54.0 // indirect
	golang.org/x/vuln v1.11.0 // indirect
	google.golang.org/protobuf v1.36.11 // indirect
	sdk.encore.dev/runtime/darwin-amd64/v2 v2.0.6 // indirect
	sdk.encore.dev/runtime/darwin-arm64/v2 v2.0.6 // indirect
	sdk.encore.dev/runtime/linux-amd64/v2 v2.0.6 // indirect
	sdk.encore.dev/runtime/linux-arm64/v2 v2.0.6 // indirect
	sdk.encore.dev/runtime/windows-amd64/v2 v2.0.6 // indirect
)

tool (
	go.uber.org/mock/mockgen
	golang.org/x/vuln/cmd/govulncheck
)
