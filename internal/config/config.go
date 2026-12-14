// Package config is the fees service's configuration, read from fees.config.toml.
package config

import (
	"errors"
	"fmt"
	"time"

	encoreconfig "sdk.encore.dev/v2/config"
)

// maxDefaultCloseGracePeriod is the longest default grace period: the longest CreateBill accepts for one bill.
const maxDefaultCloseGracePeriod = 7 * 24 * time.Hour

var fees = encoreconfig.New[Fees]("fees")

// ErrInvalid is returned by Validate for a setting outside its range.
var ErrInvalid = errors.New("invalid setting")

// Fees holds the service's settings.
type Fees struct {
	// DefaultCloseGracePeriod applies to bills created without a grace period.
	DefaultCloseGracePeriod encoreconfig.Duration `json:"default_close_grace_period"`
	// MaxLineItems is the most line items one bill accepts.
	MaxLineItems int32 `config:"min=1,max=100000" json:"max_line_items"`
	// WorkflowTimeout bounds how long the API waits on a bill workflow.
	WorkflowTimeout encoreconfig.Duration `json:"workflow_timeout"`
	// Temporal says where the bill workflows run.
	Temporal Temporal `json:"temporal"`
	// ExchangeRates says where fees in another currency than their bill's get their conversion rate.
	ExchangeRates ExchangeRates `json:"exchange_rates"`
	// Payments says who charges closed bills.
	Payments Payments `json:"payments"`
}

// ExchangeRates chooses the exchange-rate provider and holds each provider's settings.
type ExchangeRates struct {
	// Provider names the provider in use, such as "openerapi".
	Provider string `config:"min_len=1" json:"provider"`
	// OpenERAPI configures the "openerapi" provider.
	OpenERAPI OpenERAPI `json:"openerapi"`
}

// OpenERAPI locates ExchangeRate-API's open endpoint.
type OpenERAPI struct {
	// BaseURL is the endpoint, such as https://open.er-api.com/v6.
	BaseURL string `json:"base_url"`
	// RequestTimeout bounds one request to the endpoint.
	RequestTimeout encoreconfig.Duration `json:"request_timeout"`
}

// Payments chooses the payment provider.
type Payments struct {
	// Provider names the provider in use, such as "fake".
	Provider string `config:"min_len=1" json:"provider"`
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

// Validate checks the settings Encore's schema can't: a positive workflow_timeout, and a default_close_grace_period
// no longer than CreateBill accepts.
func (f Fees) Validate() error {
	if f.WorkflowTimeout.Duration <= 0 {
		return fmt.Errorf("%w: workflow_timeout is %s, want more than 0", ErrInvalid, f.WorkflowTimeout.Duration)
	}

	if grace := f.DefaultCloseGracePeriod.Duration; grace < 0 || grace > maxDefaultCloseGracePeriod {
		return fmt.Errorf("%w: default_close_grace_period is %s, want 0 to %s", ErrInvalid, grace,
			maxDefaultCloseGracePeriod)
	}

	return nil
}

// DurationOf returns d as a time.Duration.
func DurationOf(d encoreconfig.Duration) time.Duration {
	return d.Duration
}
