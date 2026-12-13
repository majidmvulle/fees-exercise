package workflow

import (
	"fmt"
	"log/slog"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/contrib/opentelemetry"
	"sdk.encore.dev/v2/metrics"
	"sdk.encore.dev/v2/tracing"
)

// instrumentationName names the Temporal SDK's tracer and meter.
const instrumentationName = "temporal-sdk-go"

// Instrument adds tracing and metrics to the options of a Temporal client, and so to the workers made from it, both
// recorded through Encore:
//   - a span for each workflow start, Update, Query and signal the API sends, and for each workflow and activity the
//     worker runs. The trace context travels in Temporal's headers, so an API request's trace continues into the
//     workflow and its activities, and their Postgres queries join it.
//   - the SDK's metrics, such as temporal_activity_execution_failed by activity type, which counts every failed
//     attempt of an activity and is what an alert on a bill that can't be stored watches.
func Instrument(options client.Options) (client.Options, error) {
	tracer, err := opentelemetry.NewTracingInterceptor(opentelemetry.TracerOptions{
		Tracer:            tracing.TracerProvider().Tracer(instrumentationName),
		TextMapPropagator: tracing.Propagator(),
	})
	if err != nil {
		return options, fmt.Errorf("building Temporal's tracing interceptor: %w", err)
	}

	options.Interceptors = append(options.Interceptors, tracer)
	options.MetricsHandler = opentelemetry.NewMetricsHandler(opentelemetry.MetricsHandlerOptions{
		Meter: metrics.MeterProvider().Meter(instrumentationName),
		// The default panics; a metric that can't be recorded is no reason to stop a worker.
		OnError: func(err error) { slog.Error("recording a Temporal metric failed", "error", err) },
	})

	return options, nil
}
