// Package main runs the fees service's Temporal worker: the bill workflows and their activities.
package main

import (
	"context"
	"log/slog"
	"net/http"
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

	temporal, err := client.Dial(client.Options{
		HostPort:  temporalSettings.HostPort,
		Namespace: temporalSettings.Namespace,
	})
	if err != nil {
		slog.Error("connecting to Temporal failed", "error", err)

		return
	}
	defer temporal.Close()

	bills := worker.New(temporal, temporalSettings.TaskQueue, worker.Options{})
	rates := exchange.NewOpenERAPI(settings.ExchangeRates.BaseURL,
		&http.Client{Timeout: config.DurationOf(settings.ExchangeRates.RequestTimeout)}, time.Now)
	workflow.Register(bills, repository.New(), payment.NewFake(), rates)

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
