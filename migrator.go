package migrator

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"reflect"
	"runtime"
)

var migrations []Migration = []Migration{
	MigrationFunc(createMigrationsTable),
}

type Migration interface {
	Name() string
	Migrate(ctx context.Context, tx *sql.Tx) error
}

type MigrationFunc func(ctx context.Context, tx *sql.Tx) error

func (mf MigrationFunc) Name() string {
	return runtime.FuncForPC(reflect.ValueOf(mf).Pointer()).Name()
}

func (mf MigrationFunc) Migrate(ctx context.Context, tx *sql.Tx) error {
	return mf(ctx, tx)
}

func Register(migration Migration) {
	migrations = append(migrations, migration)
}

func RegisterFunc(migration func(ctx context.Context, tx *sql.Tx) error) {
	Register(MigrationFunc(migration))
}

// Run executes all registered migrations in registration order. Migrations
// whose name is already recorded in the migrations table are skipped.
//
// The checksum of a migration is computed from its source code, which has to be
// part of sources. Usually that is an embed.FS declared next to the migrations:
//
//	//go:embed *.go
//	var sources embed.FS
//
// The checksum covers the function passed to RegisterFunc or the Migrate method
// of the type passed to Register, but not the code or constants they refer to.
// Comments and formatting are ignored.
//
// Run fails before executing any migration if two registered migrations share a
// name, if the source code of a migration cannot be found, or if the checksum
// of an applied migration differs from the recorded one.
func Run(db *sql.DB, sources fs.FS) error {
	if err := checkUniqueNames(migrations); err != nil {
		return err
	}
	checksums, err := computeChecksums(migrations, sources)
	if err != nil {
		return err
	}

	ctx := context.Background()

	// The table has to exist before it can be asked for applied migrations.
	err = inTx(ctx, db, func(tx *sql.Tx) error {
		return createMigrationsTable(ctx, tx)
	})
	if err != nil {
		return err
	}

	applied, err := appliedChecksums(ctx, db)
	if err != nil {
		return err
	}

	var pending []Migration
	for _, m := range migrations {
		recorded, ok := applied[m.Name()]
		if !ok {
			pending = append(pending, m)
			continue
		}
		if current := checksums[m.Name()]; current != recorded {
			return fmt.Errorf("migration %q was changed after it had been applied: recorded checksum is %q, current checksum is %q",
				m.Name(), recorded.String, current.String)
		}
	}

	for _, m := range pending {
		err := inTx(ctx, db, func(tx *sql.Tx) error {
			return apply(ctx, tx, m, checksums[m.Name()])
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// computeChecksums returns the checksums of the given migrations by name. The
// bootstrap migration has none, because its source belongs to this library and
// not to the caller.
func computeChecksums(migrations []Migration, sources fs.FS) (map[string]sql.NullString, error) {
	checksums := make(map[string]sql.NullString, len(migrations))
	for _, m := range migrations[1:] {
		sum, err := checksum(m, sources)
		if err != nil {
			return nil, fmt.Errorf("cannot compute the checksum of migration %q: %w", m.Name(), err)
		}
		checksums[m.Name()] = sql.NullString{String: sum, Valid: true}
	}
	return checksums, nil
}

func checkUniqueNames(migrations []Migration) error {
	seen := make(map[string]bool, len(migrations))
	for _, m := range migrations {
		if seen[m.Name()] {
			return fmt.Errorf("migration name %q is registered more than once", m.Name())
		}
		seen[m.Name()] = true
	}
	return nil
}

// appliedChecksums returns the recorded checksums of all applied migrations by
// name. The checksum is NULL for the bootstrap migration.
func appliedChecksums(ctx context.Context, db *sql.DB) (map[string]sql.NullString, error) {
	rows, err := db.QueryContext(ctx, "SELECT name, checksum FROM migrations")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	applied := make(map[string]sql.NullString)
	for rows.Next() {
		var name string
		var checksum sql.NullString
		if err := rows.Scan(&name, &checksum); err != nil {
			return nil, err
		}
		applied[name] = checksum
	}
	return applied, rows.Err()
}

func apply(ctx context.Context, tx *sql.Tx, m Migration, checksum sql.NullString) error {
	if err := m.Migrate(ctx, tx); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO migrations (name, checksum) VALUES ($1, $2)", m.Name(), checksum)
	return err
}

func inTx(ctx context.Context, db *sql.DB, f func(tx *sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := f(tx); err != nil {
		return errors.Join(err, tx.Rollback())
	}
	return tx.Commit()
}

func createMigrationsTable(ctx context.Context, tx *sql.Tx) error {
	statement := `
			CREATE TABLE IF NOT EXISTS migrations (
				id SERIAL PRIMARY KEY,
				name VARCHAR(256) NOT NULL,
				checksum TEXT,
				executed_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
			)
		`
	_, err := tx.ExecContext(ctx, statement)
	return err
}
