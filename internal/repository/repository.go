// Package repository keeps the Postgres copy of bills and their line items. The bill workflow writes to it before it
// acknowledges each change, and every API read is served from it.
package repository

import (
	"errors"

	"sdk.encore.dev/v2/storage/postgres"
)

var (
	// ErrNotFound is returned when the bill asked for does not exist.
	ErrNotFound = errors.New("not found")
	// ErrInvalidPageToken is returned for a page token that is malformed or was issued for different filters.
	ErrInvalidPageToken = errors.New("invalid page token")
	// ErrBillClosed is returned when a line item is written to a bill that is already closed.
	ErrBillClosed = errors.New("bill is closed")
)

var db = postgres.NewDatabase("fees", postgres.DatabaseConfig{Migrations: "migrations"})

// Store reads and writes bills. Its write methods are the bill workflow's storage, and each one is idempotent,
// because Temporal retries activities.
type Store struct {
	write postgres.DatabaseRef
	// read always uses the primary, so a read straight after an acknowledged write sees it: replica lag would break
	// the promise that reads are never behind what a client has been told.
	read postgres.DatabaseRef
}

// New returns a Store on the fees database.
func New() *Store {
	return &Store{write: db.Write(), read: db.ReadPrimary()}
}
