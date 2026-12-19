//go:build integration

package repository

import "database/sql"

func OpenAIAuthConnectionTestDB() *sql.DB {
	return integrationDB
}
