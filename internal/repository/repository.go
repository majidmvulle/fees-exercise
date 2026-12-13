// Package repository keeps finished bills and their line items in Postgres. While a bill is open its workflow is the
// only copy; when the workflow has closed and charged the bill it stores it here once, and from then on this is where
// the API reads it, including after Temporal's retention has deleted the workflow.
package repository

import (
	"errors"

	"sdk.encore.dev/v2/storage/postgres"
)

// ErrNotFound is returned when the bill asked for is not stored: it does not exist, or its workflow is still running.
var ErrNotFound = errors.New("not found")

var db = postgres.NewDatabase("fees", postgres.DatabaseConfig{Migrations: "migrations"})

// Store reads and writes finished bills. Its write method is the bill workflow's last activity, and is idempotent,
// because Temporal retries activities.
type Store struct {
	write postgres.DatabaseRef
	// read always uses the primary: the API reads a bill here once its workflow has finished, and on a replica that
	// lags, a bill just stored would be in neither place.
	read postgres.DatabaseRef
}

// New returns a Store on the fees database.
func New() *Store {
	return &Store{write: db.Write(), read: db.ReadPrimary()}
}
