package migrator_test

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gossie/migrator"
)

//go:embed lock_test.go
var lockSources embed.FS

// Not idempotent on purpose, and slow enough for concurrent runs to overlap.
func createSlowlyPostgres(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, "SELECT pg_sleep(0.5); CREATE TABLE slow (id SERIAL PRIMARY KEY)")
	return err
}

// Slower than the lock wait timeout of the MySQL container.
func createSlowlyMySQL(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, "DO SLEEP(3)"); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "CREATE TABLE slow (id SERIAL PRIMARY KEY)")
	return err
}

func createSlowlyMSSQL(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, "WAITFOR DELAY '00:00:00.5'; CREATE TABLE slow (id INT PRIMARY KEY)")
	return err
}

func panicking(ctx context.Context, tx *sql.Tx) error {
	panic("test")
}

// Ends the session that holds the lock.
func losingLockPostgres(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `
		SELECT pg_terminate_backend(pid) FROM pg_locks
		WHERE relation = 'migrations_lock'::regclass AND mode = 'RowExclusiveLock' AND pid <> pg_backend_pid()
	`)
	return err
}

func losingLockMySQL(ctx context.Context, tx *sql.Tx) error {
	var id int64
	err := tx.QueryRowContext(ctx, `
		SELECT trx_mysql_thread_id FROM information_schema.innodb_trx
		WHERE trx_rows_modified > 0 AND trx_mysql_thread_id <> CONNECTION_ID()
	`).Scan(&id)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, fmt.Sprintf("KILL %d", id))
	return err
}

// SQL Server does not allow KILL in a transaction, so this needs a connection of
// its own.
func losingLockMSSQL(ctx context.Context, tx *sql.Tx) error {
	var id int
	err := tx.QueryRowContext(ctx, `
		SELECT DISTINCT request_session_id FROM sys.dm_tran_locks
		WHERE resource_database_id = DB_ID() AND resource_type = 'KEY' AND request_mode = 'X'
			AND request_session_id <> @@SPID
	`).Scan(&id)
	if err != nil {
		return err
	}
	db, err := sql.Open(mssqlServer.driver, mssqlServer.connStr)
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.ExecContext(ctx, fmt.Sprintf("KILL %d", id))
	return err
}

func runWithTimeout(t *testing.T, db *sql.DB, d database) (err error, panicked any) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { panicked = recover() }()
		err = migrator.Run(db, d.dialect, lockSources)
	}()
	select {
	case <-done:
		return err, panicked
	case <-time.After(20 * time.Second):
		t.Fatal("Run is blocked")
		return nil, nil
	}
}

func countMigrations(t *testing.T, db *sql.DB) int {
	t.Helper()
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM migrations").Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

const (
	envDatabase   = "MIGRATOR_TEST_DATABASE"
	envConnection = "MIGRATOR_TEST_CONNECTION"
	envStart      = "MIGRATOR_TEST_START"
)

// TestHelperProcess is not a test, but the process started by
// TestConcurrentProcesses.
func TestHelperProcess(t *testing.T) {
	connStr := os.Getenv(envConnection)
	if connStr == "" {
		t.Skip("only used by TestConcurrentProcesses")
	}
	t.Cleanup(migrator.ResetMigrations)
	i := slices.IndexFunc(databases, func(d database) bool { return d.name == os.Getenv(envDatabase) })
	if i < 0 {
		t.Fatalf("unknown database %q", os.Getenv(envDatabase))
	}
	d := databases[i]
	db := d.open(t, connStr)
	defer db.Close()
	if err := db.Ping(); err != nil {
		t.Fatal(err)
	}
	start, err := time.Parse(time.RFC3339Nano, os.Getenv(envStart))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Until(start))

	migrator.RegisterFunc(d.createSlowly)
	if err := migrator.Run(db, d.dialect, lockSources); err != nil {
		t.Fatal(err)
	}
}

// Separate processes, because Run is also serialized within a process.
func TestConcurrentProcesses(t *testing.T) {
	forEachDatabase(t, func(t *testing.T, d database) {
		connStr := d.server.newDatabase(t)
		start := time.Now().Add(2 * time.Second).Format(time.RFC3339Nano)

		const processes = 5
		errs := make(chan string, processes)
		for range processes {
			go func() {
				cmd := exec.Command(os.Args[0], "-test.run=^TestHelperProcess$", "-test.timeout=60s")
				cmd.Env = append(os.Environ(), envDatabase+"="+d.name, envConnection+"="+connStr, envStart+"="+start)
				if out, err := cmd.CombinedOutput(); err != nil {
					errs <- err.Error() + "\n" + string(out)
					return
				}
				errs <- ""
			}()
		}
		for range processes {
			if err := <-errs; err != "" {
				t.Error(err)
			}
		}

		db := d.open(t, connStr)
		defer db.Close()
		if count := countMigrations(t, db); count != 1 {
			t.Errorf("there were %v migrations", count)
		}
	})
}

func TestLock(t *testing.T) {
	forEachDatabase(t, func(t *testing.T, d database) {
		db := d.connect(t)
		defer db.Close()
		t.Cleanup(migrator.ResetMigrations)
		db.SetMaxOpenConns(2)

		t.Run("lost lock", func(t *testing.T) {
			t.Cleanup(migrator.ResetMigrations)
			migrator.RegisterFunc(d.losingLock)
			err, _ := runWithTimeout(t, db, d)
			if err == nil || !strings.Contains(err.Error(), "lock was lost") {
				t.Errorf("expected an error about the lost lock, got %v", err)
			}
			if count := countMigrations(t, db); count != 0 {
				t.Errorf("the migration must be rolled back, there were %v migrations", count)
			}
		})

		t.Run("panic", func(t *testing.T) {
			t.Cleanup(migrator.ResetMigrations)
			migrator.RegisterFunc(panicking)
			if _, p := runWithTimeout(t, db, d); p != "test" {
				t.Errorf("unexpected result of recover: %v", p)
			}
		})

		t.Run("concurrent runs share a small pool", func(t *testing.T) {
			t.Cleanup(migrator.ResetMigrations)
			migrator.RegisterFunc(d.createSlowly)
			const runs = 5
			errs := make(chan error, runs)
			for range runs {
				go func() { errs <- migrator.Run(db, d.dialect, lockSources) }()
			}
			timeout := time.After(20 * time.Second)
			for range runs {
				select {
				case err := <-errs:
					if err != nil {
						t.Error(err)
					}
				case <-timeout:
					t.Fatal("Run is blocked")
				}
			}
			if count := countMigrations(t, db); count != 1 {
				t.Errorf("there were %v migrations", count)
			}
		})
	})
}

func TestSingleConnection(t *testing.T) {
	db := databases[0].open(t, "")
	defer db.Close()
	db.SetMaxOpenConns(1)
	if err := migrator.Run(db, databases[0].dialect, lockSources); err == nil || !strings.Contains(err.Error(), "two connections") {
		t.Errorf("expected an error about the connection limit, got %v", err)
	}
}
