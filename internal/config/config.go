// Package config is the fees service's configuration, read from fees.config.toml.
package config

import (
	"time"

	encoreconfig "sdk.encore.dev/v2/config"
)

var fees = encoreconfig.New[Fees]("fees")

// Fees holds the service's settings.
type Fees struct {
	// DefaultCloseGracePeriod applies to bills created without a grace period.
	DefaultCloseGracePeriod encoreconfig.Duration `json:"default_close_grace_period"`
	// MaxLineItems is the most line items one bill accepts.
	MaxLineItems int32 `config:"min=1,max=100000" json:"max_line_items"`
	// ChargeRetryWindow is how long a failing charge is retried.
	ChargeRetryWindow encoreconfig.Duration `json:"charge_retry_window"`
	// WorkflowTimeout bounds how long the API waits on a bill workflow.
	WorkflowTimeout encoreconfig.Duration `json:"workflow_timeout"`
	// Temporal says where the bill workflows run.
	Temporal Temporal `json:"temporal"`
	// ExchangeRates says where fees in another currency than their bill's get their conversion rate.
	ExchangeRates ExchangeRates `json:"exchange_rates"`
}

// ExchangeRates locates the exchange-rate provider.
type ExchangeRates struct {
	// BaseURL is the provider's open endpoint, such as https://open.er-api.com/v6.
	BaseURL string `config:"min_len=1" json:"base_url"`
	// RequestTimeout bounds one request to the provider.
	RequestTimeout encoreconfig.Duration `json:"request_timeout"`
}

// Temporal locates the Temporal service and the task queue the bill workflows run on.
type Temporal struct {
	HostPort  string `config:"min_len=1" json:"host_port"`
	Namespace string `config:"min_len=1" json:"namespace"`
	TaskQueue string `config:"min_len=1" json:"task_queue"`
}

// Get returns the current settings. They can change while the service runs; read them when needed, not once.
func Get() Fees {
	return fees.Get()
}

// DurationOf returns d as a time.Duration.
func DurationOf(d encoreconfig.Duration) time.Duration {
	return d.Duration
}
