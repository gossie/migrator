package migrator_test

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/gossie/migrator"
)

//go:embed migrator_test.go
var sources embed.FS

func TestMigrate(t *testing.T) {
	forEachDatabase(t, func(t *testing.T, d database) {
		db := d.connect(t)
		defer db.Close()
		m := migrator.New(db, d.dialect, sources)

		m.RegisterFunc(func(ctx context.Context, tx *sql.Tx) error {
			statement := `
			CREATE TABLE some_table (
				id INT PRIMARY KEY,
				name VARCHAR(256) NOT NULL
			)
		`
			_, err := tx.ExecContext(ctx, statement)
			return err
		})
		err := m.Run(context.Background())
		if err != nil {
			panic(err.Error())
		}

		var count int
		err = db.QueryRow("SELECT COUNT(*) FROM migrations").Scan(&count)
		if err != nil {
			panic(err.Error())
		}
		if count != 1 {
			t.Errorf("there were %v migrations", count)
		}
	})
}

func TestMigrationWasAlreadyApplied(t *testing.T) {
	forEachDatabase(t, func(t *testing.T, d database) {
		db := d.connect(t)
		defer db.Close()
		m := migrator.New(db, d.dialect, sources)

		m.RegisterFunc(func(ctx context.Context, tx *sql.Tx) error {
			statement := `
			CREATE TABLE some_table (
				id INT PRIMARY KEY,
				name VARCHAR(256) NOT NULL
			)
		`
			_, err := tx.ExecContext(ctx, statement)
			return err
		})

		err := m.Run(context.Background())
		if err != nil {
			panic(err.Error())
		}

		// Databases of earlier versions contain this entry. It must be ignored.
		_, err = db.Exec("INSERT INTO migrations (name) VALUES ('github.com/gossie/migrator.createMigrationsTable')")
		if err != nil {
			t.Fatal(err)
		}

		err = m.Run(context.Background())
		if err != nil {
			panic(err.Error())
		}

		var count int
		err = db.QueryRow("SELECT COUNT(*) FROM migrations").Scan(&count)
		if err != nil {
			panic(err.Error())
		}
		if count != 2 {
			t.Errorf("there were %v migrations", count)
		}
	})
}

func TestDuplicateMigrationNames(t *testing.T) {
	// sql.Open does not connect, and Run must fail before it needs to.
	db, err := sql.Open("postgres", "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	m := migrator.New(db, migrator.PostgreSQL, sources)
	// Closures created by the same function literal share one name.
	for range 2 {
		m.RegisterFunc(func(ctx context.Context, tx *sql.Tx) error {
			return nil
		})
	}

	err = m.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "registered more than once") {
		t.Errorf("expected an error about the duplicate name, got %v", err)
	}
}

func TestUnknownDialect(t *testing.T) {
	db, err := sql.Open("postgres", "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, d := range []migrator.Dialect{0, -1, 99} {
		if err := migrator.New(db, d, sources).Run(context.Background()); err == nil || !strings.Contains(err.Error(), "unknown dialect") {
			t.Errorf("expected an error about the dialect %d, got %v", d, err)
		}
	}
}

// Not idempotent on purpose: executing it twice fails.
func createUsers(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, "CREATE TABLE users (id INT PRIMARY KEY)")
	return err
}

type createOrders struct{}

func (createOrders) Name() string { return "create-orders" }

func (createOrders) Migrate(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, "CREATE TABLE orders (id INT PRIMARY KEY)")
	return err
}

func createPending(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, "CREATE TABLE pending (id INT PRIMARY KEY)")
	return err
}

func TestChecksum(t *testing.T) {
	forEachDatabase(t, func(t *testing.T, d database) {
		db := d.connect(t)
		defer db.Close()
		m := migrator.New(db, d.dialect, sources)

		m.RegisterFunc(createUsers)
		m.Register(createOrders{})
		if err := m.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := m.Run(context.Background()); err != nil {
			t.Fatalf("unchanged migrations must be accepted: %v", err)
		}

		source, err := sources.ReadFile("migrator_test.go")
		if err != nil {
			t.Fatal(err)
		}
		for table, name := range map[string]string{"users": "createUsers", "orders": "create-orders"} {
			t.Run("changed "+name, func(t *testing.T) {
				changed := strings.Replace(string(source), "CREATE TABLE "+table+" (id INT", "CREATE TABLE "+table+" (id BIGINT", 1)
				m := migrator.New(db, d.dialect, fstest.MapFS{"migrator_test.go": {Data: []byte(changed)}})
				// Registered first to show that nothing runs before the check.
				m.RegisterFunc(createPending)
				m.RegisterFunc(createUsers)
				m.Register(createOrders{})

				err := m.Run(context.Background())
				if err == nil || !strings.Contains(err.Error(), name+`" was changed`) {
					t.Errorf("expected an error about %q, got %v", name, err)
				}

				var count int
				err = db.QueryRow("SELECT COUNT(*) FROM migrations WHERE name LIKE '%createPending'").Scan(&count)
				if err != nil {
					t.Fatal(err)
				}
				if count != 0 {
					t.Error("the pending migration was executed despite the changed checksum")
				}
			})
		}
	})
}

// Every Migrator has its own migrations, so one process can migrate several
// databases and use the same migration more than once.
func TestIndependentMigrators(t *testing.T) {
	forEachDatabase(t, func(t *testing.T, d database) {
		for range 2 {
			db := d.connect(t)
			defer db.Close()
			m := migrator.New(db, d.dialect, sources)
			m.RegisterFunc(createUsers)
			if err := m.Run(context.Background()); err != nil {
				t.Fatal(err)
			}
			if count := countMigrations(t, db); count != 1 {
				t.Errorf("there were %v migrations", count)
			}
		}
	})
}

var errFailing = errors.New("failing on purpose")

func failing(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, "CREATE TABLE failing (id INT PRIMARY KEY)"); err != nil {
		return err
	}
	return errFailing
}

func TestFailedMigrationIsRolledBack(t *testing.T) {
	forEachDatabase(t, func(t *testing.T, d database) {
		if d.dialect == migrator.MySQL {
			t.Skip("MySQL cannot roll back schema changes, see TestMySQL")
		}
		db := d.connect(t)
		defer db.Close()
		m := migrator.New(db, d.dialect, sources)

		m.RegisterFunc(createUsers)
		m.RegisterFunc(failing)
		if err := m.Run(context.Background()); !errors.Is(err, errFailing) {
			t.Fatalf("unexpected error: %v", err)
		}
		if count := countMigrations(t, db); count != 1 {
			t.Errorf("only the first migration must be recorded, there were %v", count)
		}
		var tables int
		if err := db.QueryRow("SELECT COUNT(*) FROM information_schema.tables WHERE table_name = 'failing'").Scan(&tables); err != nil {
			t.Fatal(err)
		}
		if tables != 0 {
			t.Error("the table must not exist after the rollback")
		}
	})
}
