package migrator

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"reflect"
	"runtime"
	"time"
)

const (
	bootstrapAttempts = 5
	bootstrapDelay    = 100 * time.Millisecond
)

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

// Migrator executes migrations against one database. Create it with New. It must
// not be modified while Run is executing.
type Migrator struct {
	db         *sql.DB
	dialect    Dialect
	sources    fs.FS
	migrations []Migration
}

// New returns a Migrator without any migrations. It does not access the
// database, and invalid arguments are only reported by Run.
//
// The checksum of a migration is computed from its source code, which has to be
// part of sources. Usually that is an embed.FS declared next to the migrations:
//
//	//go:embed *.go
//	var sources embed.FS
func New(db *sql.DB, dialect Dialect, sources fs.FS) *Migrator {
	return &Migrator{db: db, dialect: dialect, sources: sources}
}

// Register adds a migration. Migrations are executed in the order in which they
// are registered.
func (m *Migrator) Register(migration Migration) {
	m.migrations = append(m.migrations, migration)
}

// RegisterFunc adds a function as a migration. Its name is the Go name of the
// function.
func (m *Migrator) RegisterFunc(migration func(ctx context.Context, tx *sql.Tx) error) {
	m.Register(MigrationFunc(migration))
}

// Run executes all registered migrations in registration order. Migrations
// whose name is already recorded in the migrations table are skipped.
//
// The checksum of a migration covers the function passed to RegisterFunc or the Migrate method
// of the type passed to Register, but not the code or constants they refer to.
// Comments and formatting are ignored.
//
// Run fails before executing any migration if two registered migrations share a
// name, if the source code of a migration cannot be found, or if the checksum
// of an applied migration differs from the recorded one.
//
// MySQL implicitly commits on statements that change the schema, such as CREATE
// TABLE. If a migration fails there, everything up to its last such statement
// stays in the database, although the migration is not recorded. Therefore, a
// migration for MySQL should either consist of a single schema change or only
// change data.
//
// Run holds a lock in the database while it works. Concurrent calls against the
// same database, also from other processes or hosts, wait for each other. The
// lock occupies a connection, so db has to allow at least two open connections.
//
// If ctx is done, Run stops waiting for the lock, rolls back the current
// migration and returns an error that wraps ctx.Err(). Migrations receive ctx
// and should pass it on, otherwise their current statement is not interrupted.
func (m *Migrator) Run(ctx context.Context) error {
	err := m.run(ctx)
	// Some drivers report a canceled statement with an error of their own.
	if ctxErr := ctx.Err(); err != nil && ctxErr != nil && !errors.Is(err, ctxErr) {
		return fmt.Errorf("%w: %w", ctxErr, err)
	}
	return err
}

func (m *Migrator) run(ctx context.Context) error {
	d, ok := dialects[m.dialect]
	if !ok {
		return fmt.Errorf("unknown dialect %d, use one of the constants of this package", m.dialect)
	}
	if err := checkUniqueNames(m.migrations); err != nil {
		return err
	}
	checksums, err := computeChecksums(m.migrations, m.sources)
	if err != nil {
		return err
	}

	if m.db.Stats().MaxOpenConnections == 1 {
		return errors.New("migrations need two connections, but the database handle is limited to one")
	}

	select {
	case runSlot <- struct{}{}:
		defer func() { <-runSlot }()
	case <-ctx.Done():
		return ctx.Err()
	}

	if err := bootstrap(ctx, m.db, d); err != nil {
		return err
	}
	return withLock(ctx, m.db, d, func(l *lock) error {
		return runPending(ctx, m.db, d, l, m.migrations, checksums)
	})
}

// runPending executes the pending migrations while l is held. Otherwise the set of
// applied migrations could change in the meantime.
func runPending(ctx context.Context, db *sql.DB, d dialect, l *lock, migrations []Migration, checksums map[string]sql.NullString) error {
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
			if err := apply(ctx, tx, d, m, checksums[m.Name()]); err != nil {
				return err
			}
			// Without the lock, another process may be executing m as well. This
			// comes after recording m, because MySQL cannot roll back schema
			// changes, and then m should be recorded, too.
			return l.check(ctx)
		})
		if err != nil {
			return fmt.Errorf("migration %q failed: %w", m.Name(), err)
		}
	}
	return nil
}

// computeChecksums returns the checksums of the given migrations by name.
func computeChecksums(migrations []Migration, sources fs.FS) (map[string]sql.NullString, error) {
	checksums := make(map[string]sql.NullString, len(migrations))
	for _, m := range migrations {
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
// name. Earlier versions of this library also recorded the creation of their own
// table, with NULL as checksum.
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

func apply(ctx context.Context, tx *sql.Tx, d dialect, m Migration, checksum sql.NullString) error {
	if err := m.Migrate(ctx, tx); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, d.insertMigration, m.Name(), checksum)
	return err
}

func inTx(ctx context.Context, db *sql.DB, f func(tx *sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	// Only has an effect if f panics. Otherwise the connection would leak.
	defer tx.Rollback()

	if err := f(tx); err != nil {
		// If ctx is done, the transaction may already have been rolled back.
		if rollbackErr := tx.Rollback(); !errors.Is(rollbackErr, sql.ErrTxDone) {
			err = errors.Join(err, rollbackErr)
		}
		return err
	}
	return tx.Commit()
}

// bootstrap creates the tables of this library. That happens without the lock,
// which needs one of them.
//
// Creating a table only if it does not exist is not safe against concurrent execution: in
// PostgreSQL it can fail with a unique violation in the system catalog. The next
// attempt then finds the tables of the other process. The errors differ between
// databases, so every error is retried.
func bootstrap(ctx context.Context, db *sql.DB, d dialect) error {
	var err error
	for attempt := range bootstrapAttempts {
		if attempt > 0 {
			select {
			case <-time.After(bootstrapDelay):
			case <-ctx.Done():
				return fmt.Errorf("cannot create the tables of the migrator: %w", err)
			}
		}
		err = inTx(ctx, db, func(tx *sql.Tx) error {
			return createTables(ctx, tx, d)
		})
		if err == nil {
			return nil
		}
	}
	return fmt.Errorf("cannot create the tables of the migrator: %w", err)
}

// createTables creates the tables of this library if they do not exist yet.
func createTables(ctx context.Context, tx *sql.Tx, d dialect) error {
	if _, err := tx.ExecContext(ctx, d.createMigrationsTable); err != nil {
		return err
	}
	return createLockTable(ctx, tx, d)
}
