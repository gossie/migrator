package migrator

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// runSlot serializes the calls of Run within this process, across all instances
// of Migrator, because these may share a pool. Each call needs two connections,
// so concurrent calls that wait for the lock could otherwise use up the pool and
// block the one that holds it. It is a channel and not a mutex, so that waiting
// can be canceled.
var runSlot = make(chan struct{}, 1)

// restoreTimeout limits how long restoring the settings of a connection may
// take, because that also happens after the context of Run is done.
const restoreTimeout = 5 * time.Second

// lock is held as long as its transaction is open, because that transaction has
// updated the only row of the table migrations_lock. The database releases it
// if the connection ends, for example because the process died.
type lock struct {
	tx *sql.Tx
}

// withLock calls f while holding a lock that is exclusive across all clients of
// the database. It waits until the lock is available. The table migrations_lock
// has to exist.
//
// The lock occupies a connection of its own. It cannot share the one of the
// migrations, because they are committed one by one, and because some databases
// implicitly commit on DDL statements.
func withLock(ctx context.Context, db *sql.DB, d dialect, f func(l *lock) error) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("cannot acquire the migration lock: %w", err)
	}
	defer conn.Close()

	// database/sql rolls back a transaction as soon as its context is done. That
	// must not happen here: the lock has to be held until f has returned, and the
	// connection must not return to the pool before its settings are restored.
	// The statements use ctx, so waiting for the lock can be canceled.
	//
	// Read committed, because stricter levels may report a conflict instead of
	// waiting for the current holder.
	tx, err := conn.BeginTx(context.WithoutCancel(ctx), &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("cannot acquire the migration lock: %w", err)
	}
	// There is nothing worth committing. If the rollback fails, the connection
	// is broken and the lock is gone anyway.
	defer tx.Rollback()

	if d.prepareLock != nil {
		restore, err := d.prepareLock(ctx, tx)
		if err != nil {
			return fmt.Errorf("cannot acquire the migration lock: %w", err)
		}
		defer func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), restoreTimeout)
			defer cancel()
			restore(ctx)
		}()
	}

	l := &lock{tx: tx}
	if err := l.touch(ctx); err != nil {
		return fmt.Errorf("cannot acquire the migration lock: %w", err)
	}
	return f(l)
}

// check returns an error if the lock was lost.
func (l *lock) check(ctx context.Context) error {
	if err := l.touch(ctx); err != nil {
		if ctx.Err() != nil {
			return err
		}
		return fmt.Errorf("the migration lock was lost: %w", err)
	}
	return nil
}

func (l *lock) touch(ctx context.Context) error {
	// The value has to change, because some databases do not count rows that
	// stay the same as affected.
	result, err := l.tx.ExecContext(ctx, "UPDATE migrations_lock SET counter = counter + 1 WHERE id = 1")
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("the row in the table migrations_lock is missing")
	}
	return nil
}

func createLockTable(ctx context.Context, tx *sql.Tx) error {
	statement := `
			CREATE TABLE IF NOT EXISTS migrations_lock (
				id INTEGER PRIMARY KEY,
				counter BIGINT NOT NULL
			)
		`
	if _, err := tx.ExecContext(ctx, statement); err != nil {
		return err
	}
	var count int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM migrations_lock").Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO migrations_lock (id, counter) VALUES (1, 0)")
	return err
}
