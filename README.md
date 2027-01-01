# migrator

A library to perform database migrations for Go projects. Migrations are plain Go functions that are compiled into your application.

- Every migration runs only once and in its own transaction (see [MySQL](#mysql) for a restriction).
- Checksums detect migrations that were changed after they had been applied.
- A lock in the database prevents several instances from migrating at the same time.
- The library only uses `database/sql`, you choose the driver.

PostgreSQL, MySQL and Microsoft SQL Server are supported.

## Installation

```sh
go get github.com/gossie/migrator
```

You also need a driver for your database, for example [`github.com/lib/pq`](https://github.com/lib/pq) for PostgreSQL, [`github.com/go-sql-driver/mysql`](https://github.com/go-sql-driver/mysql) for MySQL or [`github.com/microsoft/go-mssqldb`](https://github.com/microsoft/go-mssqldb) for SQL Server.

## Usage

Put the migrations into a package of their own and embed its source files. They are needed to compute the checksums.

```go
package migrations

import (
	"context"
	"database/sql"
	"embed"

	"github.com/gossie/migrator"
)

//go:embed *.go
var sources embed.FS

func Run(ctx context.Context, db *sql.DB) error {
	m := migrator.New(db, migrator.PostgreSQL, sources)
	m.RegisterFunc(createUsers)
	m.Register(addEmail{})
	return m.Run(ctx)
}

// A function is the simplest form of a migration.
func createUsers(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, "CREATE TABLE users (id SERIAL PRIMARY KEY)")
	return err
}

// Implement migrator.Migration to choose the name yourself.
type addEmail struct{}

func (addEmail) Name() string { return "add-email" }

func (addEmail) Migrate(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, "ALTER TABLE users ADD COLUMN email TEXT")
	return err
}
```

The second argument of `migrator.New` is the dialect of your database, `migrator.PostgreSQL`, `migrator.MySQL` or `migrator.MSSQL`.

Then run the migrations when your application starts:

```go
db, err := sql.Open("postgres", connectionString)
if err != nil {
	log.Fatal(err)
}
if err := migrations.Run(context.Background(), db); err != nil {
	log.Fatal(err)
}
```

Each `Migrator` has its own list of migrations, so a process can migrate several databases. Calls of `Run` within a process are executed one after the other, even for different databases. A migration must therefore not call `Run` itself.

### Cancellation

Pass a context with a timeout or one that is canceled on shutdown, for example from `signal.NotifyContext`. If it is done, `Run` stops waiting for the lock, rolls back the current migration and returns an error that wraps `ctx.Err()`. Migrations should pass their context to all statements, otherwise the current one is not interrupted.

In MySQL, schema changes cannot be rolled back, so a canceled migration can leave changes behind (see [MySQL](#mysql)).

## How it works

Migrations are executed in the order in which they are registered. Applied migrations are recorded in the table `migrations`, which the library creates itself, and are skipped from then on.

Each migration shares a transaction with the entry that records it. Use the given `*sql.Tx` for all statements, and do not commit or roll back yourself. If a migration fails, it is rolled back and `Run` returns the error together with the name of the migration. Earlier migrations stay applied, later ones are not executed.

### Names

A migration is identified by its name, which must be unique and must not change. Otherwise the migration is executed again.

| Registered with | Name |
| --- | --- |
| `Register` | The result of `Name()` |
| `RegisterFunc` | The Go name of the function including its package, such as `example.com/app/migrations.createUsers` |

With `RegisterFunc`, renaming the function or moving it to another package therefore changes the name. Avoid anonymous functions: their generated names depend on their position in the code.

### Checksums

The checksum covers the source code of the migration function or the `Migrate` method. Comments and formatting are ignored. If an applied migration was changed, `Run` returns an error and executes no pending migrations. To change the schema again, add a new migration instead of editing an old one.

`Run` also returns an error if the source code of a registered migration is not part of the given sources.

### Locking

`Run` holds a lock while it works. If several instances of your application start at the same time, for example as containers, one of them executes the migrations. The others wait and then skip what has already been applied.

The lock is a row in the table `migrations_lock`, which the library creates itself. `Run` updates the row in a transaction that stays open until all migrations are done. If the instance that holds the lock dies, the database releases it when the connection ends. If only the connection of the lock is lost, `Run` rolls back the current migration and returns an error.

The lock occupies a connection, so the `*sql.DB` must allow at least two open connections.

### MySQL

MySQL cannot roll back changes to the schema. A statement such as `CREATE TABLE` or `ALTER TABLE` immediately and permanently saves everything the migration has done so far. If a later statement fails, these changes stay in the database, but the migration is not recorded and is executed again by the next `Run`.

Therefore, a migration for MySQL should do only one of the following:

- execute a single statement that changes the schema, or
- change only data (`INSERT`, `UPDATE`, `DELETE`), with as many statements as you like.

If a schema change was applied but not recorded, for example because the application crashed in between, you have to undo it manually before the next `Run`.

By default, `github.com/go-sql-driver/mysql` accepts only one statement per `Exec`. Use several calls, or set `multiStatements=true` in the connection string.

### SQL Server

Use the driver name `sqlserver` with `sql.Open`. Changes to the schema are rolled back if a migration fails, as in PostgreSQL.

`GO` is a command of tools such as `sqlcmd`, not of the database. Where a script would need it, for example before `CREATE VIEW` or `CREATE PROCEDURE`, use a separate `Exec` instead. Statements that SQL Server does not allow in a transaction, such as `ALTER DATABASE`, cannot be used in a migration.

## Limitations

- Changes to helper functions, constants or struct fields that a migration uses are not detected.
- `Run` accepts a single `fs.FS`, and `go:embed` only reaches files in the embedding package's directory and below.
- The transaction of the lock is idle while a migration runs. If PostgreSQL is configured with `idle_in_transaction_session_timeout`, it must be longer than your longest migration. The same applies to `wait_timeout` in MySQL, which is 8 hours by default.
- There are no down migrations.

## Development

The tests start a PostgreSQL, a MySQL and a SQL Server container and require a running Docker daemon. By running them, you accept Microsoft's license terms for the [SQL Server image](https://mcr.microsoft.com/en-us/artifact/mar/mssql/server/about). It runs the Developer Edition, which must not be used in production. SQL Server needs at least 2 GB of memory.

```sh
go test ./...
```

## License

[MIT](LICENSE)
