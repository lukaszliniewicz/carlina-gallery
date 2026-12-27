//go:build integration

package database

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/testpg"
)

// TestInspectSetupTopologyAgainstPostgreSQL provisions the fixed setup topology
// and checks that the real catalogue queries recognise it.
func TestInspectSetupTopologyAgainstPostgreSQL(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, err := Open(ctx, provisionSetupTopology(t, ctx), PoolSettings{
		MaxConnections: 2,
		MinConnections: 0,
		ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal("open setup-topology test database")
	}
	defer pool.Close()

	report := InspectSetupTopology(ctx, pool)
	if !report.Healthy() {
		t.Fatalf("setup topology report = %+v, want healthy", report)
	}
	assertCompleteTopologyReport(t, report)
}

// provisionSetupTopology creates the role and database with their fixed names
// and returns the URL the application would use. It never takes over existing
// ones, so pointing the tests at a real installation cannot damage it.
func provisionSetupTopology(t *testing.T, ctx context.Context) string {
	t.Helper()
	admin := testpg.Connect(t)
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	var taken bool
	if err := admin.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_roles WHERE rolname = $1)
		OR EXISTS (SELECT FROM pg_database WHERE datname = $2)`,
		SetupTopologyApplicationRole, SetupTopologyApplicationDatabase).Scan(&taken); err != nil {
		t.Fatal(err)
	}
	if taken {
		t.Skipf("role %s or database %s already exists on the test server",
			SetupTopologyApplicationRole, SetupTopologyApplicationDatabase)
	}
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		t.Fatal(err)
	}
	password := hex.EncodeToString(random)
	role := pgx.Identifier{SetupTopologyApplicationRole}.Sanitize()
	name := pgx.Identifier{SetupTopologyApplicationDatabase}.Sanitize()
	execute := func(ctx context.Context, statement string) {
		if _, err := admin.Exec(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	// Cleanups run last in, first out: the database goes before its owner.
	execute(ctx, "CREATE ROLE "+role+" LOGIN PASSWORD '"+password+"'")
	t.Cleanup(func() { execute(context.Background(), "DROP ROLE "+role) })
	execute(ctx, "CREATE DATABASE "+name+" OWNER "+role+" TEMPLATE template0")
	t.Cleanup(func() { execute(context.Background(), "DROP DATABASE "+name+" WITH (FORCE)") })

	target := testpg.DatabaseURL(t, SetupTopologyApplicationDatabase)
	testpg.InstallExtensions(t, target)
	application, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	application.User = url.UserPassword(SetupTopologyApplicationRole, password)
	return application.String()
}
