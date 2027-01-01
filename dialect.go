package migrator

import (
	"context"
	"database/sql"
	"fmt"
)

// Dialect selects the database that Run works with. The zero value is invalid.
type Dialect int

const (
	_ Dialect = iota
	PostgreSQL
	MySQL
	MSSQL // Microsoft SQL Server
)

// dialect contains everything that differs between the supported databases.
type dialect struct {
	createMigrationsTable string
	createLockTable       string
	insertMigration       string
	// prepareLock is optional. It makes the connection of tx wait for locks
	// without a time limit, and returns a function that undoes that.
	prepareLock func(ctx context.Context, tx *sql.Tx) (restore func(context.Context), err error)
}

var dialects = map[Dialect]dialect{
	PostgreSQL: {
		createMigrationsTable: `
			CREATE TABLE IF NOT EXISTS migrations (
				id SERIAL PRIMARY KEY,
				name VARCHAR(256) NOT NULL,
				checksum TEXT,
				executed_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
			)
		`,
		createLockTable: `
			CREATE TABLE IF NOT EXISTS migrations_lock (
				id INTEGER PRIMARY KEY,
				counter BIGINT NOT NULL
			)
		`,
		insertMigration: "INSERT INTO migrations (name, checksum) VALUES ($1, $2)",
	},
	MySQL: {
		createMigrationsTable: `
			CREATE TABLE IF NOT EXISTS migrations (
				id BIGINT AUTO_INCREMENT PRIMARY KEY,
				name VARCHAR(256) NOT NULL,
				checksum TEXT,
				executed_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
			)
		`,
		createLockTable: `
			CREATE TABLE IF NOT EXISTS migrations_lock (
				id INTEGER PRIMARY KEY,
				counter BIGINT NOT NULL
			)
		`,
		insertMigration: "INSERT INTO migrations (name, checksum) VALUES (?, ?)",
		prepareLock:     prepareMySQLLock,
	},
	// SQL Server waits for locks without a time limit by default. TIMESTAMP is
	// not a point in time there, but a row version.
	MSSQL: {
		createMigrationsTable: `
			IF OBJECT_ID(N'migrations', N'U') IS NULL
			CREATE TABLE migrations (
				id BIGINT IDENTITY PRIMARY KEY,
				name NVARCHAR(256) NOT NULL,
				checksum NVARCHAR(MAX),
				executed_at DATETIME2 NOT NULL DEFAULT CURRENT_TIMESTAMP
			)
		`,
		createLockTable: `
			IF OBJECT_ID(N'migrations_lock', N'U') IS NULL
			CREATE TABLE migrations_lock (
				id INTEGER PRIMARY KEY,
				counter BIGINT NOT NULL
			)
		`,
		insertMigration: "INSERT INTO migrations (name, checksum) VALUES (@p1, @p2)",
	},
}

// maxInnoDBLockWaitTimeout is the highest value MySQL accepts, about 34 years.
const maxInnoDBLockWaitTimeout = 1073741824

// prepareMySQLLock raises the time MySQL waits for a row lock, which is 50
// seconds by default. Migrations of another process may take longer.
func prepareMySQLLock(ctx context.Context, tx *sql.Tx) (func(context.Context), error) {
	var previous int64
	if err := tx.QueryRowContext(ctx, "SELECT @@SESSION.innodb_lock_wait_timeout").Scan(&previous); err != nil {
		return nil, err
	}
	set := func(ctx context.Context, seconds int64) error {
		_, err := tx.ExecContext(ctx, fmt.Sprintf("SET SESSION innodb_lock_wait_timeout = %d", seconds))
		return err
	}
	if err := set(ctx, maxInnoDBLockWaitTimeout); err != nil {
		return nil, err
	}
	// The setting belongs to the connection, which returns to the pool. If it
	// cannot be restored, the connection is broken and will not be used again.
	return func(ctx context.Context) { _ = set(ctx, previous) }, nil
}
