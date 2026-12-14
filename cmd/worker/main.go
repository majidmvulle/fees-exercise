// Package main runs the fees service's Temporal worker: the bill workflows and their activities.
package main

import (
	"context"
	"log/slog"
	"time"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	encore "sdk.encore.dev/v2"
	"sdk.encore.dev/v2/shutdown"

	"github.com/majidmvulle/fees-exercise/internal/config"
	"github.com/majidmvulle/fees-exercise/internal/exchange"
	"github.com/majidmvulle/fees-exercise/internal/payment"
	"github.com/majidmvulle/fees-exercise/internal/repository"
	"github.com/majidmvulle/fees-exercise/internal/workflow"
)

func main() {
	defer shutdown.Exit()

	encore.Start()

	settings := config.Get()
	temporalSettings := settings.Temporal

	options, err := workflow.Instrument(client.Options{
		HostPort:      temporalSettings.HostPort,
		Namespace:     temporalSettings.Namespace,
		DataConverter: workflow.DataConverter(),
	})
	if err != nil {
		slog.Error("instrumenting the Temporal client failed", "error", err)

		return
	}

	temporal, err := client.Dial(options)
	if err != nil {
		slog.Error("connecting to Temporal failed", "error", err)

		return
	}
	defer temporal.Close()

	rates, err := exchange.New(settings.ExchangeRates, time.Now)
	if err != nil {
		slog.Error("building the exchange-rate provider failed", "error", err)

		return
	}

	payments, err := payment.New(settings.Payments)
	if err != nil {
		slog.Error("building the payment provider failed", "error", err)

		return
	}

	bills := worker.New(temporal, temporalSettings.TaskQueue, worker.Options{})
	workflow.Register(bills, repository.New(), payments, rates)

	// Stop taking new tasks when shutdown begins; Temporal hands unfinished ones to another worker.
	stop := make(chan any)

	shutdown.OnShutdown(func(context.Context) error {
		close(stop)

		return nil
	})

	if err := bills.Run(stop); err != nil {
		slog.Error("Temporal worker stopped", "error", err)
	}
}
