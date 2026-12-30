package migrator_test

import (
	"context"
	"database/sql"
	"embed"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/gossie/migrator"
)

//go:embed lock_test.go
var lockSources embed.FS

// Not idempotent on purpose, and slow enough for concurrent runs to overlap.
func createSlowly(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, "SELECT pg_sleep(0.5); CREATE TABLE slow (id SERIAL PRIMARY KEY)")
	return err
}

func panicking(ctx context.Context, tx *sql.Tx) error {
	panic("test")
}

// Ends the session that holds the lock.
func losingLock(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `
		SELECT pg_terminate_backend(pid) FROM pg_locks
		WHERE relation = 'migrations_lock'::regclass AND mode = 'RowExclusiveLock' AND pid <> pg_backend_pid()
	`)
	return err
}

func runWithTimeout(t *testing.T, db *sql.DB) (err error, panicked any) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { panicked = recover() }()
		err = migrator.Run(db, lockSources)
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
	db, err := sql.Open("postgres", connStr)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Ping(); err != nil {
		t.Fatal(err)
	}
	start, err := time.Parse(time.RFC3339Nano, os.Getenv(envStart))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Until(start))

	migrator.RegisterFunc(createSlowly)
	if err := migrator.Run(db, lockSources); err != nil {
		t.Fatal(err)
	}
}

// Separate processes, because Run is also serialized within a process.
func TestConcurrentProcesses(t *testing.T) {
	connStr := startPostgres(t)
	start := time.Now().Add(2 * time.Second).Format(time.RFC3339Nano)

	const processes = 5
	errs := make(chan string, processes)
	for range processes {
		go func() {
			cmd := exec.Command(os.Args[0], "-test.run=^TestHelperProcess$", "-test.timeout=60s")
			cmd.Env = append(os.Environ(), envConnection+"="+connStr, envStart+"="+start)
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

	db := open(t, connStr)
	defer db.Close()
	if count := countMigrations(t, db); count != 1 {
		t.Errorf("there were %v migrations", count)
	}
}

func TestLock(t *testing.T) {
	db := connectToDB(t)
	defer db.Close()
	t.Cleanup(migrator.ResetMigrations)
	db.SetMaxOpenConns(2)

	t.Run("lost lock", func(t *testing.T) {
		t.Cleanup(migrator.ResetMigrations)
		migrator.RegisterFunc(losingLock)
		err, _ := runWithTimeout(t, db)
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
		if _, p := runWithTimeout(t, db); p != "test" {
			t.Errorf("unexpected result of recover: %v", p)
		}
	})

	t.Run("concurrent runs share a small pool", func(t *testing.T) {
		t.Cleanup(migrator.ResetMigrations)
		migrator.RegisterFunc(createSlowly)
		const runs = 5
		errs := make(chan error, runs)
		for range runs {
			go func() { errs <- migrator.Run(db, lockSources) }()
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
}

func TestSingleConnection(t *testing.T) {
	db := open(t, "")
	defer db.Close()
	db.SetMaxOpenConns(1)
	if err := migrator.Run(db, lockSources); err == nil || !strings.Contains(err.Error(), "two connections") {
		t.Errorf("expected an error about the connection limit, got %v", err)
	}
}
