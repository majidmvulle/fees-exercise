// Package main runs the fees service's API: the Fees API over gRPC, gRPC-Web, Connect and REST.
package main

import (
	"log/slog"
	"os"
	"time"

	"go.temporal.io/sdk/client"
	encore "sdk.encore.dev/v2"

	"github.com/majidmvulle/fees-exercise/internal/config"
	"github.com/majidmvulle/fees-exercise/internal/handler"
	"github.com/majidmvulle/fees-exercise/internal/repository"
	"github.com/majidmvulle/fees-exercise/internal/server"
	"github.com/majidmvulle/fees-exercise/internal/workflow"
)

func main() {
	if err := config.Get().Validate(); err != nil {
		exit("the fees settings are invalid", err)
	}

	temporalSettings := config.Get().Temporal

	options, err := workflow.Instrument(client.Options{
		HostPort:      temporalSettings.HostPort,
		Namespace:     temporalSettings.Namespace,
		DataConverter: workflow.DataConverter(),
	})
	if err != nil {
		exit("instrumenting the Temporal client failed", err)
	}

	// Lazy, so the API starts while Temporal is still coming up; calls made before it is reachable fail UNAVAILABLE.
	temporal, err := client.NewLazyClient(options)
	if err != nil {
		exit("creating the Temporal client failed", err)
	}
	defer temporal.Close()

	bills := handler.NewBillHandler(
		workflow.NewClient(temporal, temporalSettings.TaskQueue), repository.New(), currentSettings, time.Now)

	mux, err := server.NewMux(bills)
	if err != nil {
		exit("fees service failed to start", err)
	}

	if err := encore.Run(mux); err != nil {
		exit("fees service stopped", err)
	}
}

// currentSettings returns the handler's settings from the current config.
func currentSettings() handler.Settings {
	fees := config.Get()

	return handler.Settings{
		DefaultCloseGracePeriod: config.DurationOf(fees.DefaultCloseGracePeriod),
		MaxLineItems:            fees.MaxLineItems,
		WorkflowTimeout:         config.DurationOf(fees.WorkflowTimeout),
	}
}

func exit(message string, err error) {
	slog.Error(message, "error", err)
	os.Exit(1)
}
