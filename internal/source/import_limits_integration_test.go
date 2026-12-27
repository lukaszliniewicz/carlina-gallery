//go:build integration

package source

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestATooLargeFileDoesNotStopTheScanPostgreSQL(t *testing.T) {
	ctx := t.Context()
	pool, err := database.Open(ctx, testdb.URL(t), database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	fixture, err := testsupport.NewSchema54Fixture(ctx, pool, testsupport.Schema54Suffix("import-limit"))
	if err != nil {
		t.Fatal(err)
	}
	session := identity.Session{ID: fixture.Actor.SessionID, User: identity.User{ID: fixture.Actor.UserID}}
	root, spool := t.TempDir(), t.TempDir()
	for name, size := range map[string]int{"small.jpg": 10, "large.jpg": 100} {
		content := append([]byte{0xff, 0xd8, 0xff, 0xe0}, make([]byte, size-4)...)
		if err := os.WriteFile(filepath.Join(root, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	manifest, err := json.Marshal(LocalRootManifest{Roots: []LocalRootManifestEntry{{ID: "photos", Label: "Photos", HostPath: root}}})
	if err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(t.TempDir(), "roots.json")
	if err := os.WriteFile(manifestPath, manifest, 0o600); err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	roots, err := LoadLocalRootsWithOptions(manifestPath, LocalRootOptions{MaximumFileBytes: 16, MaximumDiscoveryBytes: 1 << 20}, spool)
	if err != nil {
		t.Fatal(err)
	}
	defer roots.Close() //nolint:errcheck
	coordinator, err := NewCoordinatorWithOptions(repository, nil, nil, CoordinatorOptions{
		LocalRoots: roots, OriginalMaxBytes: 16, LocalOriginalSpoolDirectory: spool,
	})
	if err != nil {
		t.Fatal(err)
	}
	created, err := coordinator.CreateLocalBinding(ctx, session,
		CreateLocalBindingInput{LibraryID: fixture.LibraryID, RootID: "photos", RootPath: "/"}, "import-limit")
	if err != nil {
		t.Fatal(err)
	}
	scan, err := coordinator.ReconcileBatch(ctx, session, created.Binding.ID, "import-limit")
	if err != nil || scan.State != "completed" {
		t.Fatalf("ReconcileBatch() = %+v, %v, want a completed scan", scan, err)
	}
	var listed string
	if err := pool.QueryRow(ctx, `SELECT string_agg(name, ',') FROM carlina.source_objects WHERE state = 'active'`).Scan(&listed); err != nil {
		t.Fatal(err)
	}
	if listed != "small.jpg" || scan.ObjectsSeen != 1 || scan.IgnoredSeen != 1 {
		t.Fatalf("listed %q, %d seen and %d ignored, want only small.jpg and one ignored", listed, scan.ObjectsSeen, scan.IgnoredSeen)
	}
}
