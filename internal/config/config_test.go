package config_test

import (
	"errors"
	"testing"
	"time"

	encoreconfig "sdk.encore.dev/v2/config"

	"github.com/majidmvulle/fees-exercise/internal/config"
)

func TestFees_Validate(t *testing.T) {
	t.Parallel()

	const week = 7 * 24 * time.Hour

	tests := []struct {
		name            string
		workflowTimeout time.Duration
		defaultGrace    time.Duration
		wantErr         error
	}{
		{name: "valid", workflowTimeout: 10 * time.Second, defaultGrace: 24 * time.Hour},
		{name: "no grace period", workflowTimeout: 10 * time.Second},
		{name: "grace period of a week", workflowTimeout: 10 * time.Second, defaultGrace: week},
		{name: "zero workflow timeout", defaultGrace: 24 * time.Hour, wantErr: config.ErrInvalid},
		{
			name: "negative workflow timeout", workflowTimeout: -time.Second, defaultGrace: 24 * time.Hour,
			wantErr: config.ErrInvalid,
		},
		{
			name: "grace period over a week", workflowTimeout: 10 * time.Second, defaultGrace: week + time.Second,
			wantErr: config.ErrInvalid,
		},
		{
			name: "negative grace period", workflowTimeout: 10 * time.Second, defaultGrace: -time.Second,
			wantErr: config.ErrInvalid,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fees := config.Fees{
				WorkflowTimeout:         encoreconfig.Duration{Duration: tt.workflowTimeout},
				DefaultCloseGracePeriod: encoreconfig.Duration{Duration: tt.defaultGrace},
			}

			if err := fees.Validate(); !errors.Is(err, tt.wantErr) {
				t.Errorf("Validate() = %v, want %v", err, tt.wantErr)
			}
		})
	}
}
