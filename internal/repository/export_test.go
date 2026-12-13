package repository

import "sdk.encore.dev/v2/storage/postgres"

// DatabaseForTest gives tests in repository_test the raw database, to write rows the Store never would and check
// that the schema refuses them.
func DatabaseForTest() postgres.DatabaseRef {
	return db.Write()
}
