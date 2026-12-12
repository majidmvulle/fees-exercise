// Package main runs the fees service: the Fees API over gRPC, gRPC-Web, Connect and REST.
package main

import (
	"log/slog"
	"os"

	encore "sdk.encore.dev/v2"

	"github.com/majidmvulle/fees-exercise/fees/internal/handler"
	"github.com/majidmvulle/fees-exercise/fees/internal/server"
)

func main() {
	mux, err := server.NewMux(handler.NewBillHandler())
	if err != nil {
		slog.Error("fees service failed to start", "error", err)
		os.Exit(1)
	}

	if err := encore.Run(mux); err != nil {
		slog.Error("fees service stopped", "error", err)
		os.Exit(1)
	}
}
