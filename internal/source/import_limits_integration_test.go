//go:build integration

package source

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/importsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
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

// scanAndPrepare runs one scan and the preparation that it queues.
func scanAndPrepare(t *testing.T, ctx context.Context, pool *pgxpool.Pool, coordinator *Coordinator,
	session identity.Session, bindingID string,
) Scan {
	t.Helper()
	scan, err := coordinator.ReconcileBatch(ctx, session, bindingID, "import-limit")
	if err != nil || scan.State != "completed" {
		t.Fatalf("ReconcileBatch() = %+v, %v, want a completed scan", scan, err)
	}
	preparation, err := coordinator.GetLatestPreparation(ctx, session, bindingID)
	if err != nil {
		t.Fatal(err)
	}
	jobID, payload := sourcePreparationJob(t, ctx, pool, preparation.ID)
	batch, err := coordinator.repository.processPreparationBatch(ctx, claimExactPreparationJob(t, ctx, pool, jobID),
		payload, maximumPreparationBatchSize)
	if err != nil || batch.State != "enqueued" {
		t.Fatalf("processPreparationBatch() = %+v, %v", batch, err)
	}
	return scan
}

func requestedPhotos(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var names string
	if err := pool.QueryRow(t.Context(), `
		SELECT COALESCE(string_agg(source_name, ',' ORDER BY source_name), '')
		FROM carlina.source_materializations WHERE state = 'requested'`).Scan(&names); err != nil {
		t.Fatal(err)
	}
	return names
}

func TestTheLargestFileAppliesToTheNextScanOfAFolderPostgreSQL(t *testing.T) {
	ctx := t.Context()
	pool, fixture, session := importLimitTestPool(t)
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
	roots, err := LoadLocalRootsWithOptions(manifestPath, LocalRootOptions{}, spool)
	if err != nil {
		t.Fatal(err)
	}
	defer roots.Close() //nolint:errcheck
	coordinator, err := NewCoordinatorWithOptions(repository, nil, nil, CoordinatorOptions{
		LocalRoots: roots, ImportLimits: importsettings.New(settings.NewRecords(pool)), LocalOriginalSpoolDirectory: spool,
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
	scan := scanAndPrepare(t, ctx, pool, coordinator, session, created.Binding.ID)
	if requested := requestedPhotos(t, pool); requested != "small.jpg" || scan.ObjectsSeen != 1 || scan.IgnoredSeen != 1 {
		t.Fatalf("requested %q, %d seen and %d ignored, want only small.jpg and one ignored", requested, scan.ObjectsSeen, scan.IgnoredSeen)
	}

	saveLargestFile(t, pool, 100)
	scanAndPrepare(t, ctx, pool, coordinator, session, created.Binding.ID)
	if requested := requestedPhotos(t, pool); requested != "large.jpg,small.jpg" {
		t.Fatalf("requested %q after raising the limit, want both", requested)
	}
	both := listed()

	saveLargestFile(t, pool, importLimitTestSmall)
	scanAndPrepare(t, ctx, pool, coordinator, session, created.Binding.ID)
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

type oneLargePhotoDAV struct {
	davClient
	content []byte
}

func (dav *oneLargePhotoDAV) ListDAVDirectory(context.Context, string, string, []byte, string) ([]nextcloud.DAVEntry, error) {
	length := int64(len(dav.content))
	return []nextcloud.DAVEntry{
		denseCollectionEntry("/Photos", "Photos", "1", "one"),
		{Path: "/Photos/large.jpg", Name: "large.jpg", FileID: "2", ETag: `"v1"`, MediaType: "image/jpeg", ContentLength: &length},
	}, nil
}

func (dav *oneLargePhotoDAV) OpenDAVFile(context.Context, string, string, []byte, nextcloud.DAVFileRequest) (nextcloud.DAVFileResponse, error) {
	length := int64(len(dav.content))
	return nextcloud.DAVFileResponse{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(dav.content)),
		ContentLength: length, TotalLength: length, MediaType: "image/jpeg", ETag: `"v1"`}, nil
}

func TestAPhotoFromNextcloudThatWasTooLargeComesInAfterRaisingTheLimitPostgreSQL(t *testing.T) {
	ctx := t.Context()
	const address = "https://cloud.example.test"
	pool, fixture, session := importLimitTestPool(t)
	cipher, err := identity.NewCredentialCipher([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	hasher, err := identity.NewArgon2idHasher(identity.Argon2Parameters{
		Memory: 19 * 1024, Iterations: 2, Parallelism: 1, SaltLength: 16, KeyLength: 32,
	})
	if err != nil {
		t.Fatal(err)
	}
	identities, err := identity.NewWithOptions(pool, hasher, identity.SessionPolicy{
		IdleTimeout: 10 * time.Minute, AbsoluteTimeout: time.Hour, MapFilterTTL: 2 * time.Minute,
		PasswordConcurrency: 1, LoginFailureLimit: 3, LoginLockDuration: time.Minute,
	}, identity.RepositoryOptions{CredentialCipher: cipher})
	if err != nil {
		t.Fatal(err)
	}
	server := saveNextcloudServer(t, ctx, pool, identities, address)
	flow, secret, err := identities.CreateNextcloudFlow(ctx, &session, server, address+"/login/v2/flow", address+"/login/v2/poll",
		[]byte("import-limit-poll-token-0123456789"), "import-limit")
	if err != nil {
		t.Fatal(err)
	}
	poll, err := identities.AcquireNextcloudFlow(ctx, &session, flow.ID, secret)
	if err != nil {
		t.Fatal(err)
	}
	account, _, err := identities.CompleteNextcloudFlow(ctx, server, poll, identity.NextcloudAccountInput{
		ServerURL: address, UserID: "person", LoginName: "person",
	}, []byte("import-limit-app-password"), "test", "import-limit")
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	dav := &oneLargePhotoDAV{davClient: &integrationDAV{}, content: append([]byte{0xff, 0xd8, 0xff, 0xe0}, make([]byte, 96)...)}
	coordinator, err := newCoordinatorWithBinder(repository, identities, testDAVBinder{client: dav},
		CoordinatorOptions{ImportLimits: importsettings.New(settings.NewRecords(pool))})
	if err != nil {
		t.Fatal(err)
	}
	grant, err := coordinator.CreateGrant(ctx, session, CreateGrantInput{
		ConnectorAccountID: account.ID, LibraryID: fixture.LibraryID, RootPath: "/Photos",
	}, "import-limit")
	if err != nil {
		t.Fatal(err)
	}
	open := func() (MaterializationOriginal, jobs.Lease, error) {
		t.Helper()
		claimed, found, err := repository.jobs.ClaimKind(ctx, "source", "source.materialize", "import-limit")
		if err != nil || !found {
			t.Fatalf("claim the materialization: found=%t err=%v", found, err)
		}
		var id string
		if err := pool.QueryRow(ctx, `
			SELECT materialization_id::text FROM carlina.source_materializations
			WHERE materialization_job_id = $1::uuid`, claimed.ID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		original, err := coordinator.OpenMaterialization(ctx, claimed.CurrentLease(), id)
		return original, claimed.CurrentLease(), err
	}

	saveLargestFile(t, pool, importLimitTestSmall)
	scanAndPrepare(t, ctx, pool, coordinator, session, grant.Grant.ID)
	_, lease, err := open()
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("OpenMaterialization() over the limit = %v, want ErrTooLarge", err)
	}
	if _, err := coordinator.FailMaterialization(ctx, lease, jobs.Failure{
		Code: "source.object_too_large", Message: "too large", Retryable: false,
	}); err != nil {
		t.Fatal(err)
	}

	saveLargestFile(t, pool, 100)
	scanAndPrepare(t, ctx, pool, coordinator, session, grant.Grant.ID)
	original, _, err := open()
	if err != nil {
		t.Fatalf("OpenMaterialization() after raising the limit = %v", err)
	}
	defer original.Body.Close() //nolint:errcheck
	if content, err := io.ReadAll(original.Body); err != nil || !bytes.Equal(content, dav.content) {
		t.Fatalf("read %d bytes, %v, want the photo", len(content), err)
	}
}
