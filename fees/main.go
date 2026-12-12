// Package main runs the fees service: the Fees API over gRPC, Connect and REST.
package main

import (
	"log/slog"
	"net/http"
	"os"

	"connectrpc.com/grpchealth"
	encore "sdk.encore.dev/v2"
)

// serviceName is the fully qualified name reported by the gRPC health check.
const serviceName = "fees.v1.BillService"

func main() {
	mux := http.NewServeMux()
	mux.Handle(grpchealth.NewHandler(grpchealth.NewStaticChecker(serviceName)))

	if err := encore.Run(mux); err != nil {
		slog.Error("fees service stopped", "error", err)
		os.Exit(1)
	}
}
