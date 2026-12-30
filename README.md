# migrator

A library to perform database migrations for Go projects. Migrations are plain Go functions that are compiled into your application.

- Every migration runs only once and in its own transaction.
- Checksums detect migrations that were changed after they had been applied.
- A lock in the database prevents several instances from migrating at the same time.
- The library only uses `database/sql`, you choose the driver.

Currently, only PostgreSQL is supported.

## Installation

```sh
go get github.com/gossie/migrator
```

You also need a PostgreSQL driver, for example [`github.com/lib/pq`](https://github.com/lib/pq).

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

func Run(db *sql.DB) error {
	migrator.RegisterFunc(createUsers)
	migrator.Register(addEmail{})
	return migrator.Run(db, sources)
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

Then run the migrations when your application starts:

```go
db, err := sql.Open("postgres", connectionString)
if err != nil {
	log.Fatal(err)
}
if err := migrations.Run(db); err != nil {
	log.Fatal(err)
}
```

Register each migration only once per process. The registry is global, so calling `migrations.Run` from the example a second time returns an error about duplicate names.

## How it works

Migrations are executed in the order in which they are registered. Applied migrations are recorded in the table `migrations`, which the library creates itself, and are skipped from then on.

Each migration shares a transaction with the entry that records it. Use the given `*sql.Tx` for all statements, and do not commit or roll back yourself. If a migration fails, it is rolled back and `Run` returns the error. Earlier migrations stay applied, later ones are not executed.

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

## Limitations

- Changes to helper functions, constants or struct fields that a migration uses are not detected.
- `Run` accepts a single `fs.FS`, and `go:embed` only reaches files in the embedding package's directory and below.
- The transaction of the lock is idle while a migration runs. If PostgreSQL is configured with `idle_in_transaction_session_timeout`, it must be longer than your longest migration.
- There are no down migrations.

## Development

The tests start a PostgreSQL container and require a running Docker daemon.

```sh
go test ./...
```

## License

[MIT](LICENSE)
