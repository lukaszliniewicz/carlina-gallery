//go:build integration

package source

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/importsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// The fake files are 10 and 100 bytes; this limit is between them.
const importLimitTestSmall = 16

func importLimitTestPool(t *testing.T) (*pgxpool.Pool, testsupport.Schema54Fixture, identity.Session) {
	t.Helper()
	pool, err := database.Open(t.Context(), testdb.URL(t), database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	fixture, err := testsupport.NewSchema54Fixture(t.Context(), pool, testsupport.Schema54Suffix("import-limit"))
	if err != nil {
		t.Fatal(err)
	}
	return pool, fixture, identity.Session{ID: fixture.Actor.SessionID, User: identity.User{ID: fixture.Actor.UserID}}
}

func saveLargestFile(t *testing.T, pool *pgxpool.Pool, largest int64) {
	t.Helper()
	if err := testsupport.SaveImportLimits(t.Context(), pool, largest, 1<<20); err != nil {
		t.Fatal(err)
	}
}

// scanAndImport runs one scan and asks for the photos that it found.
func scanAndImport(t *testing.T, coordinator *Coordinator, session identity.Session, bindingID string) Scan {
	t.Helper()
	scan, err := coordinator.ReconcileBatch(t.Context(), session, bindingID, "import-limit")
	if err != nil || scan.State != "completed" {
		t.Fatalf("ReconcileBatch() = %+v, %v, want a completed scan", scan, err)
	}
	if _, err := coordinator.TopUpImports(t.Context()); err != nil {
		t.Fatal(err)
	}
	return scan
}

func requestedPhotos(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var names string
	if err := pool.QueryRow(t.Context(), `
		SELECT COALESCE(string_agg(file.name, ',' ORDER BY file.name), '')
		FROM carlina.source_materializations AS import
		JOIN carlina.source_objects AS file ON file.source_object_id = import.source_object_id
		WHERE import.state = 'requested'`).Scan(&names); err != nil {
		t.Fatal(err)
	}
	return names
}

func TestTheLargestFileAppliesToTheNextScanOfAFolderPostgreSQL(t *testing.T) {
	ctx := t.Context()
	pool, fixture, session := importLimitTestPool(t)
	root := t.TempDir()
	for name, size := range map[string]int{"small.jpg": 10, "large.jpg": 100} {
		content := append([]byte{0xff, 0xd8, 0xff, 0xe0}, make([]byte, size-4)...)
		if err := os.WriteFile(filepath.Join(root, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	coordinator, err := NewCoordinatorWithOptions(repository, nil, nil, CoordinatorOptions{
		LocalRoots: localRootsForTest(t, root), ImportLimits: importsettings.New(settings.NewRecords(pool)),
	})
	if err != nil {
		t.Fatal(err)
	}
	saveLargestFile(t, pool, importLimitTestSmall)
	created, err := coordinator.CreateLocalBinding(ctx, session,
		CreateLocalBindingInput{LibraryID: fixture.LibraryID, RootID: "photos", RootPath: "/"}, "import-limit")
	if err != nil {
		t.Fatal(err)
	}

	listed := func() (names string) {
		t.Helper()
		if err := pool.QueryRow(ctx, `
			SELECT string_agg(name || ' ' || etag, ',' ORDER BY name)
			FROM carlina.source_objects WHERE state = 'active'`).Scan(&names); err != nil {
			t.Fatal(err)
		}
		return names
	}
	scan := scanAndImport(t, coordinator, session, created.Binding.ID)
	if requested := requestedPhotos(t, pool); requested != "small.jpg" || scan.ObjectsSeen != 1 || scan.IgnoredSeen != 1 {
		t.Fatalf("requested %q, %d seen and %d ignored, want only small.jpg and one ignored", requested, scan.ObjectsSeen, scan.IgnoredSeen)
	}

	saveLargestFile(t, pool, 100)
	scanAndImport(t, coordinator, session, created.Binding.ID)
	if requested := requestedPhotos(t, pool); requested != "large.jpg,small.jpg" {
		t.Fatalf("requested %q after raising the limit, want both", requested)
	}
	both := listed()

	saveLargestFile(t, pool, importLimitTestSmall)
	scanAndImport(t, coordinator, session, created.Binding.ID)
	if after := listed(); after != both {
		t.Fatalf("listed %q after lowering the limit, want the unchanged %q", after, both)
	}

	// A scan planned a week ahead comes forward once the interval is shorter.
	if _, err := pool.Exec(ctx, `UPDATE carlina.source_bindings SET next_reconcile_at = clock_timestamp() + interval '7 days'`); err != nil {
		t.Fatal(err)
	}
	if due, err := coordinator.ScheduleReconciliations(ctx, time.Minute, 10); err != nil || due.Eligible != 0 {
		t.Fatalf("ScheduleReconciliations() = %+v, %v, want nothing due yet", due, err)
	}
	var withinAMinute bool
	if err := pool.QueryRow(ctx, `
		SELECT bool_and(next_reconcile_at <= clock_timestamp() + interval '1 minute')
		FROM carlina.source_bindings`).Scan(&withinAMinute); err != nil || !withinAMinute {
		t.Fatalf("next scan within a minute = %t, %v", withinAMinute, err)
	}
}
