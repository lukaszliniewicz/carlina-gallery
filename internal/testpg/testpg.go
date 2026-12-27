// Package testpg creates throwaway PostgreSQL databases for integration tests.
//
// It knows nothing about Carlina's schema, so the database package itself can
// use it. Tests that need the current schema use package testdb.
package testpg

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// ServerVariable names the disposable PostgreSQL server that tests may use, as
// a URL for a role that can create databases and extensions. "make test-db"
// starts such a server and sets the variable.
const ServerVariable = "CARLINA_TEST_POSTGRES_URL"

const adminTimeout = 60 * time.Second

// extensions are installed by the database administrator, not by migrations.
var extensions = []string{"vector", "postgis", "pg_trgm"}

// Empty returns the URL of a new database that is dropped after the test. It
// has the required extensions but no schema.
func Empty(t testing.TB) string {
	t.Helper()
	target := create(t, "template0")
	InstallExtensions(t, target)
	return target
}

// InstallExtensions prepares a database for Carlina's migrations.
func InstallExtensions(t testing.TB, databaseURL string) {
	t.Helper()
	for _, extension := range extensions {
		execute(t, databaseURL, "CREATE EXTENSION IF NOT EXISTS "+quote(extension))
	}
}

// FromTemplate returns the URL of a new copy of an existing database on the
// test server. The copy is dropped after the test.
func FromTemplate(t testing.TB, template string) string {
	t.Helper()
	return create(t, template)
}

// Connect opens an administrative connection to the test server. It skips the
// test when no server is configured.
func Connect(t testing.TB) *pgx.Conn {
	t.Helper()
	return connect(t, server(t).String())
}

func connect(t testing.TB, databaseURL string) *pgx.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), adminTimeout)
	defer cancel()
	connection, err := pgx.Connect(ctx, databaseURL)
	if err != nil {
		t.Fatalf("connect to the test database server: %v", err)
	}
	return connection
}

// DatabaseURL returns the URL of a named database on the test server.
func DatabaseURL(t testing.TB, name string) string {
	t.Helper()
	target := *server(t)
	target.Path = "/" + name
	return target.String()
}

func create(t testing.TB, template string) string {
	t.Helper()
	random := make([]byte, 8)
	if _, err := rand.Read(random); err != nil {
		t.Fatal(err)
	}
	name := "test_" + hex.EncodeToString(random)
	admin := server(t).String()
	execute(t, admin, "CREATE DATABASE "+quote(name)+" TEMPLATE "+quote(template))
	t.Cleanup(func() { execute(t, admin, "DROP DATABASE IF EXISTS "+quote(name)+" WITH (FORCE)") })
	return DatabaseURL(t, name)
}

func execute(t testing.TB, databaseURL, statement string) {
	t.Helper()
	connection := connect(t, databaseURL)
	ctx, cancel := context.WithTimeout(context.Background(), adminTimeout)
	defer cancel()
	defer connection.Close(ctx) //nolint:errcheck
	if _, err := connection.Exec(ctx, statement); err != nil {
		t.Fatalf("%s: %v", statement, err)
	}
}

func server(t testing.TB) *url.URL {
	t.Helper()
	value := os.Getenv(ServerVariable)
	if value == "" {
		t.Skipf("%s is not set; run the database tests with make test-db", ServerVariable)
	}
	parsed, err := url.Parse(value)
	if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") {
		t.Fatalf("%s must be a postgres:// URL", ServerVariable)
	}
	return parsed
}

func quote(name string) string { return pgx.Identifier{name}.Sanitize() }
