package migrator_test

import (
	"context"
	"database/sql"
	"embed"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/gossie/migrator"
	_ "github.com/lib/pq"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
)

//go:embed migrator_test.go
var sources embed.FS

func connectToDB(t *testing.T) *sql.DB {
	return open(t, startPostgres(t))
}

func open(t *testing.T, connStr string) *sql.DB {
	t.Helper()
	db, err := sql.Open("postgres", connStr)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func startPostgres(t *testing.T) string {
	ctx := context.Background()

	pgContainer, err := postgres.Run(
		ctx,
		"postgres:19.0-alpine",
		// postgres.WithInitScripts(filepath.Join("..", "testdata", "init-db.sql")),
		postgres.WithDatabase("test-db"),
		postgres.WithUsername("postgres"),
		postgres.WithPassword("postgres"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).WithStartupTimeout(30*time.Second)),
	)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := pgContainer.Terminate(ctx); err != nil {
			t.Fatalf("failed to terminate pgContainer: %s", err)
		}
	})

	connStr, err := pgContainer.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	return connStr
}

func TestMigrate(t *testing.T) {
	db := connectToDB(t)
	defer db.Close()
	t.Cleanup(migrator.ResetMigrations)

	migrator.RegisterFunc(func(ctx context.Context, tx *sql.Tx) error {
		statement := `
			CREATE TABLE IF NOT EXISTS some_table (
				id SERIAL PRIMARY KEY,
				name VARCHAR(256) NOT NULL
			)
		`
		_, err := tx.ExecContext(ctx, statement)
		return err
	})
	err := migrator.Run(db, sources)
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
}

func TestMigrationWasAlreadyApplied(t *testing.T) {
	db := connectToDB(t)
	defer db.Close()
	t.Cleanup(migrator.ResetMigrations)

	migrator.RegisterFunc(func(ctx context.Context, tx *sql.Tx) error {
		statement := `
			CREATE TABLE IF NOT EXISTS some_table (
				id SERIAL PRIMARY KEY,
				name VARCHAR(256) NOT NULL
			)
		`
		_, err := tx.ExecContext(ctx, statement)
		return err
	})

	err := migrator.Run(db, sources)
	if err != nil {
		panic(err.Error())
	}

	// Databases of earlier versions contain this entry. It must be ignored.
	_, err = db.Exec("INSERT INTO migrations (name) VALUES ('github.com/gossie/migrator.createMigrationsTable')")
	if err != nil {
		t.Fatal(err)
	}

	err = migrator.Run(db, sources)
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
}

func TestDuplicateMigrationNames(t *testing.T) {
	t.Cleanup(migrator.ResetMigrations)

	// sql.Open does not connect, and Run must fail before it needs to.
	db, err := sql.Open("postgres", "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Closures created by the same function literal share one name.
	for range 2 {
		migrator.RegisterFunc(func(ctx context.Context, tx *sql.Tx) error {
			return nil
		})
	}

	err = migrator.Run(db, sources)
	if err == nil || !strings.Contains(err.Error(), "registered more than once") {
		t.Errorf("expected an error about the duplicate name, got %v", err)
	}
}

// Not idempotent on purpose: executing it twice fails.
func createUsers(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, "CREATE TABLE users (id SERIAL PRIMARY KEY)")
	return err
}

type createOrders struct{}

func (createOrders) Name() string { return "create-orders" }

func (createOrders) Migrate(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, "CREATE TABLE orders (id SERIAL PRIMARY KEY)")
	return err
}

func createPending(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, "CREATE TABLE pending (id SERIAL PRIMARY KEY)")
	return err
}

func TestChecksum(t *testing.T) {
	db := connectToDB(t)
	defer db.Close()
	t.Cleanup(migrator.ResetMigrations)

	migrator.RegisterFunc(createUsers)
	migrator.Register(createOrders{})
	if err := migrator.Run(db, sources); err != nil {
		t.Fatal(err)
	}
	if err := migrator.Run(db, sources); err != nil {
		t.Fatalf("unchanged migrations must be accepted: %v", err)
	}

	source, err := sources.ReadFile("migrator_test.go")
	if err != nil {
		t.Fatal(err)
	}
	for table, name := range map[string]string{"users": "createUsers", "orders": "create-orders"} {
		t.Run("changed "+name, func(t *testing.T) {
			migrator.ResetMigrations()
			// Registered first to show that nothing runs before the check.
			migrator.RegisterFunc(createPending)
			migrator.RegisterFunc(createUsers)
			migrator.Register(createOrders{})

			changed := strings.Replace(string(source), "CREATE TABLE "+table+" (id SERIAL", "CREATE TABLE "+table+" (id BIGSERIAL", 1)
			err := migrator.Run(db, fstest.MapFS{"migrator_test.go": {Data: []byte(changed)}})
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
}
