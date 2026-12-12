module github.com/majidmvulle/fees-exercise

go 1.27.4

toolchain go1.27.5

require (
	buf.build/gen/go/bufbuild/protovalidate/protocolbuffers/go v1.36.12-20260825204119-511051f7f437.2
	connectrpc.com/connect/v2 v2.2.0
	connectrpc.com/grpchealth/v2 v2.1.0
	connectrpc.com/grpcreflect/v2 v2.0.0
	connectrpc.com/validate v0.9.0
	connectrpc.com/vanguard v0.6.0
	github.com/google/uuid v1.6.0
	go.uber.org/mock v0.6.0
	google.golang.org/genproto v0.0.0-20261208174415-ec42e8b014cb
	google.golang.org/genproto/googleapis/api v0.0.0-20261202194610-22e8acf14972
	google.golang.org/protobuf v1.36.12
	sdk.encore.dev/v2 v2.0.6
)

require (
	buf.build/go/protovalidate v1.4.1 // indirect
	cel.dev/cel-go v0.33.2 // indirect
	cel.dev/expr v0.25.3 // indirect
	connectrpc.com/connect v1.21.1 // indirect
	github.com/antlr4-go/antlr/v4 v4.13.1 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/coder/websocket v1.8.15 // indirect
	github.com/go-logr/logr v1.4.4 // indirect
	github.com/go-logr/stdr v1.2.2 // indirect
	go.opentelemetry.io/auto/sdk v1.2.1 // indirect
	go.opentelemetry.io/otel v1.46.0 // indirect
	go.opentelemetry.io/otel/metric v1.46.0 // indirect
	go.opentelemetry.io/otel/trace v1.46.0 // indirect
	go.yaml.in/yaml/v3 v3.0.5 // indirect
	golang.org/x/exp v0.0.0-20260820142414-ca536658362e // indirect
	golang.org/x/mod v0.44.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
	golang.org/x/telemetry v0.0.0-20261209163622-71384a4e5764 // indirect
	golang.org/x/text v0.45.0 // indirect
	golang.org/x/tools v0.54.0 // indirect
	golang.org/x/vuln v1.11.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20261202194610-22e8acf14972 // indirect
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
