package migrator_test

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"strings"
	"testing"

	"github.com/gossie/migrator"
)

//go:embed mysql_test.go
var mysqlSources embed.FS

func failingAfterDDL(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, "CREATE TABLE leftover (id INT PRIMARY KEY)"); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO missing_table VALUES (1)")
	return err
}

func failingAfterInsert(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, "INSERT INTO existing VALUES (1)"); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO missing_table VALUES (1)")
	return err
}

func TestMySQL(t *testing.T) {
	d := database{name: "mysql", dialect: migrator.MySQL, server: mysqlServer}
	db := d.connect(t)
	defer db.Close()

	count := func(t *testing.T, query string) int {
		t.Helper()
		var n int
		if err := db.QueryRow(query).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// Documents a limitation: MySQL cannot roll back schema changes.
	t.Run("failure after schema change", func(t *testing.T) {
		m := migrator.New(db, d.dialect, mysqlSources)
		m.RegisterFunc(failingAfterDDL)
		if err := m.Run(context.Background()); err == nil || !strings.Contains(err.Error(), `failingAfterDDL" failed: `) {
			t.Fatalf("expected an error that names the migration, got %v", err)
		}
		if n := count(t, "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = 'leftover'"); n != 1 {
			t.Errorf("expected the table to remain, found %v", n)
		}
		if n := countMigrations(t, db); n != 0 {
			t.Errorf("the failed migration must not be recorded, there were %v migrations", n)
		}
	})

	t.Run("failure after data change", func(t *testing.T) {
		m := migrator.New(db, d.dialect, mysqlSources)
		if _, err := db.Exec("CREATE TABLE existing (id INT PRIMARY KEY)"); err != nil {
			t.Fatal(err)
		}
		m.RegisterFunc(failingAfterInsert)
		if err := m.Run(context.Background()); err == nil {
			t.Fatal("expected an error")
		}
		if n := count(t, "SELECT COUNT(*) FROM existing"); n != 0 {
			t.Errorf("the data must be rolled back, there were %v rows", n)
		}
	})

	t.Run("lock wait timeout is restored", func(t *testing.T) {
		if err := migrator.New(db, d.dialect, mysqlSources).Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		checkLockWaitTimeout(t, db)
	})

	// Without an interrupted statement, the connection of the lock survives the
	// cancellation and returns to the pool.
	t.Run("lock wait timeout is restored after cancellation", func(t *testing.T) {
		db := d.connect(t)
		defer db.Close()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		m := migrator.New(db, d.dialect, mysqlSources)
		m.RegisterFunc(func(context.Context, *sql.Tx) error {
			cancel()
			return nil
		})
		if err := m.Run(ctx); !errors.Is(err, context.Canceled) {
			t.Errorf("expected the error of the context, got %v", err)
		}
		if db.Stats().Idle == 0 {
			t.Error("there is no pooled connection to check")
		}
		checkLockWaitTimeout(t, db)
		if n := countMigrations(t, db); n != 0 {
			t.Errorf("the canceled migration must not be recorded, there were %v migrations", n)
		}
	})
}

func checkLockWaitTimeout(t *testing.T, db *sql.DB) {
	t.Helper()
	// Hold all pooled connections at once, so that each is checked.
	for range db.Stats().Idle {
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		var seconds int
		if err := conn.QueryRowContext(context.Background(), "SELECT @@SESSION.innodb_lock_wait_timeout").Scan(&seconds); err != nil {
			t.Fatal(err)
		}
		if seconds != 1 {
			t.Errorf("the timeout of a pooled connection is %v seconds", seconds)
		}
	}
}
