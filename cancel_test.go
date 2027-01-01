package migrator_test

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gossie/migrator"
)

//go:embed cancel_test.go lock_test.go
var cancelSources embed.FS

func TestCancel(t *testing.T) {
	forEachDatabase(t, func(t *testing.T, d database) {
		db := d.connect(t)
		defer db.Close()
		// Leaked connections would block the next Run.
		db.SetMaxOpenConns(3)

		// Creates the tables of the library.
		if err := migrator.New(db, d.dialect, cancelSources).Run(context.Background()); err != nil {
			t.Fatal(err)
		}

		t.Run("while another process holds the lock", func(t *testing.T) {
			tx, err := db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := tx.Exec("UPDATE migrations_lock SET counter = counter + 1"); err != nil {
				t.Fatal(err)
			}

			// Longer than the lock wait timeout of the MySQL container.
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			start := time.Now()
			err = migrator.New(db, d.dialect, cancelSources).Run(ctx)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("expected the error of the context, got %v", err)
			}
			if elapsed := time.Since(start); elapsed > 10*time.Second {
				t.Errorf("Run returned only after %v", elapsed)
			}
		})

		t.Run("while another call is running", func(t *testing.T) {
			started, finish := make(chan struct{}), make(chan struct{})
			first := migrator.New(db, d.dialect, cancelSources)
			first.RegisterFunc(func(context.Context, *sql.Tx) error {
				close(started)
				<-finish
				return nil
			})
			done := make(chan error, 1)
			go func() { done <- first.Run(context.Background()) }()
			select {
			case <-started:
			case err := <-done:
				t.Fatalf("the first call ended early: %v", err)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			if err := migrator.New(db, d.dialect, cancelSources).Run(ctx); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("expected the error of the context, got %v", err)
			}
			close(finish)
			if err := <-done; err != nil {
				t.Error(err)
			}
		})

		t.Run("during a migration", func(t *testing.T) {
			before := countMigrations(t, db)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			m := migrator.New(db, d.dialect, cancelSources)
			m.RegisterFunc(func(ctx context.Context, tx *sql.Tx) error {
				time.AfterFunc(100*time.Millisecond, cancel)
				return d.createSlowly(ctx, tx)
			})
			err := m.Run(ctx)
			if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "migration \"") {
				t.Errorf("expected the error of the context and the name of the migration, got %v", err)
			}
			if count := countMigrations(t, db); count != before {
				t.Errorf("the canceled migration must not be recorded, there were %v migrations", count-before)
			}

			// The lock is free again, and the migration left nothing behind.
			if err := m.Run(context.Background()); err != nil {
				t.Errorf("the next Run failed: %v", err)
			}
		})
	})
}
