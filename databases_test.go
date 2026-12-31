package migrator_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/gossie/migrator"
	_ "github.com/lib/pq"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/mysql"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
)

// startupTimeout is generous, because MySQL initializes itself on first start.
const startupTimeout = 3 * time.Minute

type migration = func(ctx context.Context, tx *sql.Tx) error

// database describes a supported database and the migrations that need its
// specific SQL.
type database struct {
	name         string // also the name of the driver
	dialect      migrator.Dialect
	server       *server
	createSlowly migration
	losingLock   migration
}

var databases = []database{
	{"postgres", migrator.PostgreSQL, postgresServer, createSlowlyPostgres, losingLockPostgres},
	{"mysql", migrator.MySQL, mysqlServer, createSlowlyMySQL, losingLockMySQL},
}

func forEachDatabase(t *testing.T, f func(t *testing.T, d database)) {
	for _, d := range databases {
		t.Run(d.name, func(t *testing.T) { f(t, d) })
	}
}

func (d database) connect(t *testing.T) *sql.DB {
	return d.open(t, d.server.newDatabase(t))
}

func (d database) open(t *testing.T, connStr string) *sql.DB {
	t.Helper()
	db, err := sql.Open(d.name, connStr)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

// server is a container that is shared by all tests, because starting one is
// slow. Every test uses a database of its own.
type server struct {
	driver string
	run    func(ctx context.Context) (container testcontainers.Container, connStr string, err error)

	container testcontainers.Container
	connStr   string
	err       error
	databases int
}

// initialDatabase is only used to create the databases of the tests.
const initialDatabase = "initial"

// newDatabase returns the connection string of a new, empty database. It starts
// the container if necessary.
func (s *server) newDatabase(t *testing.T) string {
	t.Helper()
	if s.container == nil && s.err == nil {
		s.container, s.connStr, s.err = s.run(context.Background())
	}
	if s.err != nil {
		t.Fatal(s.err)
	}

	db, err := sql.Open(s.driver, s.connStr)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s.databases++
	name := fmt.Sprintf("test_%d", s.databases)
	if _, err := db.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	return strings.Replace(s.connStr, "/"+initialDatabase, "/"+name, 1)
}

var (
	postgresServer = &server{driver: "postgres", run: runPostgres}
	mysqlServer    = &server{driver: "mysql", run: runMySQL}
)

func TestMain(m *testing.M) {
	code := m.Run()
	for _, s := range []*server{postgresServer, mysqlServer} {
		if err := testcontainers.TerminateContainer(s.container); err != nil {
			fmt.Fprintln(os.Stderr, "failed to terminate a container:", err)
			code = 1
		}
	}
	os.Exit(code)
}

func runPostgres(ctx context.Context) (testcontainers.Container, string, error) {
	container, err := postgres.Run(
		ctx,
		"postgres:19.0-alpine",
		postgres.WithDatabase(initialDatabase),
		postgres.WithUsername("postgres"),
		postgres.WithPassword("postgres"),
		testcontainers.WithWaitStrategyAndDeadline(startupTimeout,
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).WithStartupTimeout(startupTimeout)),
	)
	if err != nil {
		return nil, "", errors.Join(err, testcontainers.TerminateContainer(container))
	}
	connStr, err := container.ConnectionString(ctx, "sslmode=disable")
	return container, connStr, err
}

func runMySQL(ctx context.Context) (testcontainers.Container, string, error) {
	container, err := mysql.Run(
		ctx,
		"mysql:8.4",
		mysql.WithDatabase(initialDatabase),
		// Only root may create databases and end the sessions of others.
		mysql.WithUsername("root"),
		mysql.WithPassword("mysql"),
		// The default of 50 seconds would hide that waiting for the migration
		// lock is limited.
		testcontainers.WithCmdArgs("--innodb-lock-wait-timeout=1"),
		// The data does not have to survive, and memory is faster.
		testcontainers.WithTmpfs(map[string]string{"/var/lib/mysql": "rw"}),
		testcontainers.WithWaitStrategyAndDeadline(startupTimeout,
			wait.ForLog("port: 3306  MySQL Community Server").WithStartupTimeout(startupTimeout)),
	)
	if err != nil {
		return nil, "", errors.Join(err, testcontainers.TerminateContainer(container))
	}
	connStr, err := container.ConnectionString(ctx)
	return container, connStr, err
}
