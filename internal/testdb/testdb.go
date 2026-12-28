// Package testdb gives each integration test its own database with the current
// schema.
//
// The migrations run once per schema and server. Every test then gets a copy of
// that database, so tests share nothing and can run in any order.
package testdb

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photos"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testpg"
)

const (
	templateLock    = 0x6361726c696e61 // "carlina"; test processes build the template one at a time.
	templateTimeout = 5 * time.Minute
)

var (
	templateMutex sync.Mutex
	templateReady string
)

// URL returns the URL of a fresh database with every migration applied. After
// the test, the list of photos must be right, and the database is dropped.
func URL(t testing.TB) string {
	t.Helper()
	url := testpg.FromTemplate(t, template(t))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		connection, err := pgx.Connect(ctx, url)
		if err != nil {
			t.Errorf("connect to compare the list of photos: %v", err)
			return
		}
		defer connection.Close(ctx) //nolint:errcheck
		wrong, err := photos.Differences(ctx, connection)
		if err != nil || len(wrong) != 0 {
			t.Errorf("the list is wrong about %d photos, somebody has not called photos.Refresh: %v %v", len(wrong), wrong[:min(len(wrong), 5)], err)
		}
	})
	return url
}

func template(t testing.TB) string {
	t.Helper()
	templateMutex.Lock()
	defer templateMutex.Unlock()
	if templateReady != "" {
		return templateReady
	}
	name, err := templateName()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), templateTimeout)
	defer cancel()
	connection := testpg.Connect(t)
	defer connection.Close(ctx) //nolint:errcheck
	// The lock belongs to this connection, so closing it always releases it.
	if _, err := connection.Exec(ctx, `SELECT pg_advisory_lock($1)`, int64(templateLock)); err != nil {
		t.Fatalf("lock the test database template: %v", err)
	}
	var exists bool
	if err := connection.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_database WHERE datname = $1)`, name).Scan(&exists); err != nil {
		t.Fatalf("look up the test database template: %v", err)
	}
	if !exists {
		if err := buildTemplate(ctx, t, connection, name); err != nil {
			t.Fatalf("build the test database template: %v", err)
		}
	}
	templateReady = name
	return name
}

// buildTemplate migrates under a temporary name, so an interrupted build is
// never mistaken for a finished template.
func buildTemplate(ctx context.Context, t testing.TB, connection *pgx.Conn, name string) error {
	building, final := pgx.Identifier{name + "_building"}.Sanitize(), pgx.Identifier{name}.Sanitize()
	if _, err := connection.Exec(ctx, "DROP DATABASE IF EXISTS "+building+" WITH (FORCE)"); err != nil {
		return err
	}
	if _, err := connection.Exec(ctx, "CREATE DATABASE "+building+" TEMPLATE template0"); err != nil {
		return err
	}
	target := testpg.DatabaseURL(t, name+"_building")
	testpg.InstallExtensions(t, target)
	pool, err := database.Open(ctx, target,
		database.PoolSettings{MaxConnections: 2, ConnectTimeout: 10 * time.Second})
	if err != nil {
		return err
	}
	_, err = database.ApplyMigrations(ctx, pool)
	pool.Close()
	if err != nil {
		return err
	}
	_, err = connection.Exec(ctx, "ALTER DATABASE "+building+" RENAME TO "+final)
	return err
}

func templateName() (string, error) {
	migrations, err := database.LoadMigrations()
	if err != nil {
		return "", err
	}
	digest := sha256.New()
	for _, migration := range migrations {
		_, _ = fmt.Fprintf(digest, "%d %s\n", migration.Version, migration.Checksum)
	}
	return "carlina_template_" + hex.EncodeToString(digest.Sum(nil))[:16], nil
}
