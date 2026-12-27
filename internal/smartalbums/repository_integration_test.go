//go:build integration

package smartalbums

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

type smartAlbumFixture struct {
	Pool     *pgxpool.Pool
	Library  string
	Owner    Actor
	Manager  Actor
	Contrib  Actor
	Viewer   Actor
	OwnerID  string
	ViewerID string
}

func TestSmartAlbumLifecycleAuthorizationReplayAndHistory(t *testing.T) {
	fixture := openSmartAlbumFixture(t)
	ctx := context.Background()
	repository, err := NewRepository(fixture.Pool)
	if err != nil {
		t.Fatal(err)
	}
	expression := Expression{FilenameTerms: []string{"Photo"}, Sort: SortCaptureOldest}
	createInput := Input{LibraryID: fixture.Library, Operation: Create, Name: "Family photos", Expression: expression, IdempotencyKey: "smart-lifecycle-create"}
	created, err := repository.Apply(ctx, fixture.Owner, createInput)
	if err != nil {
		t.Fatal(err)
	}
	if created.Album.Generation != 1 || created.Album.Archived || len(created.History) != 1 || created.History[0].Operation != Create {
		t.Fatalf("created status = %+v", created)
	}
	if got, want := created.Album.Expression.FilenameTerms, []string{"photo"}; len(got) != 1 || got[0] != want[0] {
		t.Fatalf("created canonical terms = %v, want %v", got, want)
	}

	listed, err := repository.List(ctx, fixture.Owner, fixture.Library, "", 10)
	if err != nil || len(listed.Albums) != 1 || listed.Albums[0].ID != created.Album.ID {
		t.Fatalf("list = %+v, %v", listed, err)
	}
	status, err := repository.Status(ctx, fixture.Viewer, created.Album.ID)
	if err != nil || status.Album.ID != created.Album.ID {
		t.Fatalf("viewer status = %+v, %v", status, err)
	}

	if _, err := repository.Apply(ctx, fixture.Viewer, Input{SmartAlbumID: created.Album.ID, ExpectedGeneration: 1, Operation: Rename, Name: "Viewer cannot rename", IdempotencyKey: "smart-viewer-rename"}); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("viewer write error = %v, want ErrAccessDenied", err)
	}
	renamed, err := repository.Apply(ctx, fixture.Manager, Input{SmartAlbumID: created.Album.ID, ExpectedGeneration: 1, Operation: Rename, Name: "Renamed photos", IdempotencyKey: "smart-lifecycle-rename"})
	if err != nil || renamed.Album.Generation != 2 || renamed.Album.Name != "Renamed photos" {
		t.Fatalf("manager rename = %+v, %v", renamed, err)
	}
	updated, err := repository.Apply(ctx, fixture.Contrib, Input{SmartAlbumID: created.Album.ID, ExpectedGeneration: 2, Operation: UpdateExpression, Expression: Expression{FilenameTerms: []string{"holiday"}, Sort: SortCaptureNewest}, IdempotencyKey: "smart-lifecycle-update"})
	if err != nil || updated.Album.Generation != 3 || updated.Album.Expression.FilenameTerms[0] != "holiday" {
		t.Fatalf("contributor update = %+v, %v", updated, err)
	}
	if _, err := repository.Apply(ctx, fixture.Manager, Input{SmartAlbumID: created.Album.ID, ExpectedGeneration: 1, Operation: Archive, IdempotencyKey: "smart-stale-archive"}); !errors.Is(err, ErrGeneration) {
		t.Fatalf("stale CAS error = %v, want ErrGeneration", err)
	}
	archived, err := repository.Apply(ctx, fixture.Owner, Input{SmartAlbumID: created.Album.ID, ExpectedGeneration: 3, Operation: Archive, IdempotencyKey: "smart-lifecycle-archive"})
	if err != nil || !archived.Album.Archived || archived.Album.Generation != 4 {
		t.Fatalf("archive = %+v, %v", archived, err)
	}
	if _, err := repository.Apply(ctx, fixture.Owner, Input{SmartAlbumID: created.Album.ID, ExpectedGeneration: 4, Operation: UpdateExpression, Expression: Expression{FilenameTerms: []string{"blocked"}, Sort: SortCaptureOldest}, IdempotencyKey: "smart-archived-update"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("archived update error = %v, want ErrInvalidInput", err)
	}
	reactivated, err := repository.Apply(ctx, fixture.Owner, Input{SmartAlbumID: created.Album.ID, ExpectedGeneration: 4, Operation: Reactivate, IdempotencyKey: "smart-lifecycle-reactivate"})
	if err != nil || reactivated.Album.Archived || reactivated.Album.Generation != 5 {
		t.Fatalf("reactivate = %+v, %v", reactivated, err)
	}
	restored, err := repository.Apply(ctx, fixture.Owner, Input{SmartAlbumID: created.Album.ID, ExpectedGeneration: 5, Operation: RestoreExpression, RestoreRevisionID: created.History[0].RevisionID, IdempotencyKey: "smart-lifecycle-restore"})
	if err != nil || restored.Album.Generation != 6 || restored.Album.Expression.FilenameTerms[0] != "photo" {
		t.Fatalf("restore = %+v, %v", restored, err)
	}

	replayed, err := repository.Apply(ctx, fixture.Owner, createInput)
	if err != nil || !replayed.Replayed || replayed.Album.ID != created.Album.ID {
		t.Fatalf("exact replay = %+v, %v", replayed, err)
	}
	if _, err := repository.Apply(ctx, fixture.Owner, Input{LibraryID: fixture.Library, Operation: Create, Name: "Different replay", Expression: expression, IdempotencyKey: createInput.IdempotencyKey}); !errors.Is(err, ErrReplayConflict) {
		t.Fatalf("divergent replay error = %v, want ErrReplayConflict", err)
	}

	var auditCount int
	if err := fixture.Pool.QueryRow(ctx, `SELECT count(*) FROM carlina.audit_events WHERE subject_type='smart_album' AND subject_id=$1`, created.Album.ID).Scan(&auditCount); err != nil {
		t.Fatal(err)
	}
	if auditCount != 6 {
		t.Fatalf("smart album audit count = %d, want 6 successful non-replay commands", auditCount)
	}
}

func TestSmartAlbumRevocationAndConcurrentCreateEpoch(t *testing.T) {
	fixture := openSmartAlbumFixture(t)
	ctx := context.Background()
	repository, err := NewRepository(fixture.Pool)
	if err != nil {
		t.Fatal(err)
	}
	created, err := repository.Apply(ctx, fixture.Owner, Input{LibraryID: fixture.Library, Operation: Create, Name: "Revocation", Expression: Expression{FilenameTerms: []string{"photo"}, Sort: SortCaptureOldest}, IdempotencyKey: "smart-revocation-create"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.Pool.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='test-revoked' WHERE session_id=$1::uuid`, fixture.Owner.SessionID); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.Status(ctx, fixture.Owner, created.Album.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoked session status error = %v, want ErrNotFound", err)
	}

	const writers = 4
	var wait sync.WaitGroup
	errs := make(chan error, writers)
	start := make(chan struct{})
	for index := 0; index < writers; index++ {
		index := index
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			_, applyErr := repository.Apply(ctx, fixture.Manager, Input{
				LibraryID: fixture.Library, Operation: Create,
				Name:           fmt.Sprintf("Concurrent %d", index),
				Expression:     Expression{FilenameTerms: []string{fmt.Sprintf("term%d", index)}, Sort: SortCaptureOldest},
				IdempotencyKey: fmt.Sprintf("smart-concurrent-%d", index),
			})
			errs <- applyErr
		}()
	}
	close(start)
	wait.Wait()
	close(errs)
	for applyErr := range errs {
		if applyErr != nil {
			t.Fatalf("concurrent smart create error = %v", applyErr)
		}
	}
	var epoch int64
	if err := fixture.Pool.QueryRow(ctx, `SELECT generation FROM carlina.smart_album_library_projection_states WHERE library_id=$1::uuid`, fixture.Library).Scan(&epoch); err != nil {
		t.Fatal(err)
	}
	if epoch != writers+1 {
		t.Fatalf("smart album projection epoch = %d, want %d", epoch, writers+1)
	}
}

func TestSmartAlbumConcurrentExactReplayAndDelayedDivergentReplay(t *testing.T) {
	fixture := openSmartAlbumFixture(t)
	ctx := context.Background()
	repository, err := NewRepository(fixture.Pool)
	if err != nil {
		t.Fatal(err)
	}
	input := Input{LibraryID: fixture.Library, Operation: Create, Name: "Concurrent exact", Expression: Expression{FilenameTerms: []string{"photo"}, Sort: SortCaptureOldest}, IdempotencyKey: "smart-concurrent-exact"}
	const callers = 8
	start := make(chan struct{})
	statuses := make(chan Status, callers)
	errs := make(chan error, callers)
	var wait sync.WaitGroup
	for index := 0; index < callers; index++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			status, applyErr := repository.Apply(ctx, fixture.Owner, input)
			statuses <- status
			errs <- applyErr
		}()
	}
	close(start)
	wait.Wait()
	close(statuses)
	close(errs)
	var albumID string
	replays := 0
	for status := range statuses {
		if status.Album.ID == "" {
			t.Fatal("concurrent exact replay returned an empty album")
		}
		if albumID == "" {
			albumID = status.Album.ID
		} else if status.Album.ID != albumID {
			t.Fatalf("concurrent exact replay IDs differ: %q and %q", albumID, status.Album.ID)
		}
		if status.Replayed {
			replays++
		}
	}
	for applyErr := range errs {
		if applyErr != nil {
			t.Fatalf("concurrent exact replay error = %v", applyErr)
		}
	}
	if replays != callers-1 {
		t.Fatalf("concurrent exact replay count = %d, want %d", replays, callers-1)
	}

	renamed, err := repository.Apply(ctx, fixture.Owner, Input{SmartAlbumID: albumID, ExpectedGeneration: 1, Operation: Rename, Name: "After exact", IdempotencyKey: "smart-concurrent-followup"})
	if err != nil || renamed.Album.Generation != 2 {
		t.Fatalf("follow-up head = %+v, %v", renamed, err)
	}
	delayed, err := repository.Apply(ctx, fixture.Owner, input)
	if err != nil || !delayed.Replayed || delayed.Album.Generation != 2 {
		t.Fatalf("delayed exact replay = %+v, %v", delayed, err)
	}
	if _, err := repository.Apply(ctx, fixture.Owner, Input{LibraryID: fixture.Library, Operation: Create, Name: "Divergent after head", Expression: input.Expression, IdempotencyKey: input.IdempotencyKey}); !errors.Is(err, ErrReplayConflict) {
		t.Fatalf("delayed divergent replay error = %v, want ErrReplayConflict", err)
	}
	var roots, revisions, audits, epoch int
	if err := fixture.Pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM carlina.smart_albums WHERE library_id=$1::uuid),(SELECT count(*) FROM carlina.smart_album_revisions WHERE library_id=$1::uuid),(SELECT count(*) FROM carlina.audit_events WHERE library_id=$1::uuid AND subject_type='smart_album'),(SELECT generation FROM carlina.smart_album_library_projection_states WHERE library_id=$1::uuid)`, fixture.Library).Scan(&roots, &revisions, &audits, &epoch); err != nil {
		t.Fatal(err)
	}
	if roots != 1 || revisions != 2 || audits != 2 || epoch != 2 {
		t.Fatalf("concurrent exact cardinality roots=%d revisions=%d audits=%d epoch=%d, want 1/2/2/2", roots, revisions, audits, epoch)
	}
}

func TestSmartAlbumDirectImmutableAndProjectionGuards(t *testing.T) {
	fixture := openSmartAlbumFixture(t)
	ctx := context.Background()
	repository, err := NewRepository(fixture.Pool)
	if err != nil {
		t.Fatal(err)
	}
	created, err := repository.Apply(ctx, fixture.Owner, Input{LibraryID: fixture.Library, Operation: Create, Name: "Guards", Expression: Expression{FilenameTerms: []string{"photo"}, Sort: SortCaptureOldest}, IdempotencyKey: "smart-guards-create"})
	if err != nil {
		t.Fatal(err)
	}
	assertSmartAlbumCommitFails(t, ctx, fixture.Pool, `UPDATE carlina.smart_albums SET created_at=created_at WHERE smart_album_id=$1::uuid`, created.Album.ID)
	assertSmartAlbumCommitFails(t, ctx, fixture.Pool, `DELETE FROM carlina.smart_album_revisions WHERE smart_album_id=$1::uuid`, created.Album.ID)
	assertSmartAlbumCommitFails(t, ctx, fixture.Pool, `DELETE FROM carlina.smart_album_states WHERE smart_album_id=$1::uuid`, created.Album.ID)
	assertSmartAlbumCommitFails(t, ctx, fixture.Pool, `DELETE FROM carlina.smart_album_library_projection_states WHERE library_id=$1::uuid`, fixture.Library)
	assertSmartAlbumCommitFails(t, ctx, fixture.Pool, `UPDATE carlina.smart_album_states SET generation=generation+2 WHERE smart_album_id=$1::uuid`, created.Album.ID)
}

func TestSmartAlbumDirectPublicationAuthorityAndAuditGuards(t *testing.T) {
	fixture := openSmartAlbumFixture(t)
	ctx := context.Background()
	repository, err := NewRepository(fixture.Pool)
	if err != nil {
		t.Fatal(err)
	}
	created, err := repository.Apply(ctx, fixture.Owner, Input{LibraryID: fixture.Library, Operation: Create, Name: "Publication", Expression: Expression{FilenameTerms: []string{"photo"}, Sort: SortCaptureOldest}, IdempotencyKey: "smart-publication-create"})
	if err != nil {
		t.Fatal(err)
	}

	// A full adjacent state/epoch publication is not enough without the audit.
	if err = directSmartRename(ctx, fixture.Pool, fixture.Owner, created.Album, "No audit", "smart-direct-no-audit", false); err == nil {
		t.Fatal("structural direct publication without audit committed")
	}
	// The same structural command plus exactly matching current-transaction audit
	// is accepted for a still-authorized contributor-class actor.
	if err = directSmartRename(ctx, fixture.Pool, fixture.Owner, created.Album, "Audited direct", "smart-direct-audited", true); err != nil {
		t.Fatalf("matching same-transaction audit direct publication = %v", err)
	}
	status, err := repository.Status(ctx, fixture.Owner, created.Album.ID)
	if err != nil || status.Album.Generation != 2 || status.Album.Name != "Audited direct" {
		t.Fatalf("audited direct status = %+v, %v", status, err)
	}

	// A historical matching audit cannot prove a fresh direct publication.
	details := `{"operation":"rename","generation":3,"library_projection_generation":3}`
	if _, err = fixture.Pool.Exec(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,outcome,request_id,details) VALUES($1::uuid,$2::uuid,$3::uuid,'smart_album.rename','smart_album',$4,'success',$5,$6::jsonb)`, fixture.Owner.UserID, fixture.Owner.SessionID, fixture.Library, created.Album.ID, "smart-direct-stale-audit", details); err != nil {
		t.Fatal(err)
	}
	if err = directSmartRename(ctx, fixture.Pool, fixture.Owner, status.Album, "Stale audit", "smart-direct-stale-audit", false); err == nil {
		t.Fatal("stale prior audit satisfied direct publication")
	}

	if err = directSmartRename(ctx, fixture.Pool, fixture.Viewer, status.Album, "Viewer direct", "smart-direct-viewer", true); err == nil {
		t.Fatal("viewer direct publication committed")
	}
	outsiderID := insertSmartAlbumUser(t, ctx, fixture.Pool, "outsider", "Smart outsider")
	outsider := insertSmartAlbumSession(t, ctx, fixture.Pool, outsiderID, "smart-outsider")
	if err = directSmartRename(ctx, fixture.Pool, outsider, status.Album, "Nonmember direct", "smart-direct-nonmember", true); err == nil {
		t.Fatal("nonmember direct publication committed")
	}
	if _, err = fixture.Pool.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='test' WHERE session_id=$1::uuid`, fixture.Manager.SessionID); err != nil {
		t.Fatal(err)
	}
	if err = directSmartRename(ctx, fixture.Pool, fixture.Manager, status.Album, "Revoked direct", "smart-direct-revoked", true); err == nil {
		t.Fatal("revoked direct publication committed")
	}
}

func TestSmartAlbumPublicationAuthorityRevokeAfterWaits(t *testing.T) {
	fixture := openSmartAlbumFixture(t)
	ctx := context.Background()
	repository, err := NewRepository(fixture.Pool)
	if err != nil {
		t.Fatal(err)
	}
	created, err := repository.Apply(ctx, fixture.Owner, Input{LibraryID: fixture.Library, Operation: Create, Name: "Publication lock", Expression: Expression{FilenameTerms: []string{"photo"}, Sort: SortCaptureOldest}, IdempotencyKey: "smart-publication-lock-create"})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := fixture.Pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err = prepareDirectSmartRename(ctx, tx, fixture.Owner, created.Album, "Lock first", "smart-direct-lock-first", true); err != nil {
		t.Fatal(err)
	}
	// Execute this exact deferred publication fence now. It takes share locks on
	// the live session/user/membership witnesses while the transaction remains
	// open, so a subsequent revoke must wait instead of slipping in first.
	if _, err = tx.Exec(ctx, `SET CONSTRAINTS carlina.smart_album_revisions_publication_authority_valid IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	revoked := make(chan error, 1)
	go func() {
		_, revokeErr := fixture.Pool.Exec(context.Background(), `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp() WHERE library_id=$1::uuid AND user_id=$2::uuid`, fixture.Library, fixture.Owner.UserID)
		revoked <- revokeErr
	}()
	select {
	case revokeErr := <-revoked:
		t.Fatalf("revoke completed before publication released its authority lock: %v", revokeErr)
	case <-time.After(150 * time.Millisecond):
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if revokeErr := <-revoked; revokeErr != nil {
		t.Fatal(revokeErr)
	}
}

func TestSmartAlbumPublicationAuthorityRevokeBeforeDeferredFenceFails(t *testing.T) {
	fixture := openSmartAlbumFixture(t)
	ctx := context.Background()
	repository, err := NewRepository(fixture.Pool)
	if err != nil {
		t.Fatal(err)
	}
	created, err := repository.Apply(ctx, fixture.Owner, Input{LibraryID: fixture.Library, Operation: Create, Name: "Publication revoke first", Expression: Expression{FilenameTerms: []string{"photo"}, Sort: SortCaptureOldest}, IdempotencyKey: "smart-publication-revoke-first-create"})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := fixture.Pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err = prepareDirectSmartRename(ctx, tx, fixture.Owner, created.Album, "Must not publish", "smart-direct-revoke-first", true); err != nil {
		t.Fatal(err)
	}
	revokeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if _, err = fixture.Pool.Exec(revokeCtx, `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp() WHERE library_id=$1::uuid AND user_id=$2::uuid`, fixture.Library, fixture.Owner.UserID); err != nil {
		t.Fatalf("revoke before deferred publication fence: %v", err)
	}
	if err = tx.Commit(ctx); err == nil {
		t.Fatal("direct publication committed after authority was revoked first")
	} else {
		assertSmartAlbumCode(t, err, "23514")
	}
	var generation, epoch, revisions, audits int64
	var name string
	if err = fixture.Pool.QueryRow(ctx, `SELECT state.generation,state.name,epoch.generation,(SELECT count(*) FROM carlina.smart_album_revisions revision WHERE revision.smart_album_id=state.smart_album_id),(SELECT count(*) FROM carlina.audit_events audit WHERE audit.subject_type='smart_album' AND audit.subject_id=state.smart_album_id::text) FROM carlina.smart_album_states state JOIN carlina.smart_album_library_projection_states epoch ON epoch.library_id=state.library_id WHERE state.smart_album_id=$1::uuid`, created.Album.ID).Scan(&generation, &name, &epoch, &revisions, &audits); err != nil {
		t.Fatal(err)
	}
	if generation != 1 || name != created.Album.Name || epoch != 1 || revisions != 1 || audits != 1 {
		t.Fatalf("failed revoked publication leaked state: generation=%d name=%q epoch=%d revisions=%d audits=%d", generation, name, epoch, revisions, audits)
	}
}

// directSmartRename deliberately bypasses Repository.Apply. It builds a fully
// valid adjacent revision/head/epoch triple so a failure isolates the deferred
// publication authority/audit fence rather than an earlier shape guard.
func directSmartRename(ctx context.Context, pool *pgxpool.Pool, actor Actor, album SmartAlbum, name, requestID string, audit bool) error {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err = prepareDirectSmartRename(ctx, tx, actor, album, name, requestID, audit); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func prepareDirectSmartRename(ctx context.Context, tx pgx.Tx, actor Actor, album SmartAlbum, name, requestID string, audit bool) error {
	var revisionID string
	if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&revisionID); err != nil {
		return err
	}
	nextGeneration := album.Generation + 1
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.smart_album_revisions(smart_album_revision_id,smart_album_id,library_id,generation,operation,predecessor_revision_id,name,archived,expression_version,filename_terms,capture_after,capture_before,exact_tag_node_ids,tag_branch_node_ids,static_album_id,sort,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) VALUES($1::uuid,$2::uuid,$3::uuid,$4,'rename',$5::uuid,$6,false,1,$7::text[],$8,$9,$10::uuid[],$11::uuid[],$12::uuid,$13,$14::uuid,$15::uuid,$16,$17,$18)`, revisionID, album.ID, album.LibraryID, nextGeneration, album.HeadRevisionID, name, album.Expression.FilenameTerms, nullableTime(album.Expression.CaptureAfter), nullableTime(album.Expression.CaptureBefore), album.Expression.ExactTagNodeIDs, album.Expression.TagBranchNodeIDs, nullUUID(album.Expression.StaticAlbumID), album.Expression.Sort, actor.UserID, actor.SessionID, requestID, "direct-"+requestID, strings.Repeat("d", 64)); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.smart_album_states SET generation=$3,head_smart_album_revision_id=$4::uuid,name=$5,updated_at=clock_timestamp() WHERE smart_album_id=$1::uuid AND library_id=$2::uuid AND generation=$6`, album.ID, album.LibraryID, nextGeneration, revisionID, name, album.Generation); err != nil {
		return err
	}
	var epoch int64
	if err := tx.QueryRow(ctx, `UPDATE carlina.smart_album_library_projection_states SET generation=generation+1,updated_at=clock_timestamp() WHERE library_id=$1::uuid RETURNING generation`, album.LibraryID).Scan(&epoch); err != nil {
		return err
	}
	if audit {
		details := fmt.Sprintf(`{"operation":"rename","generation":%d,"library_projection_generation":%d}`, nextGeneration, epoch)
		if _, err := tx.Exec(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,outcome,request_id,details) VALUES($1::uuid,$2::uuid,$3::uuid,'smart_album.rename','smart_album',$4,'success',$5,$6::jsonb)`, actor.UserID, actor.SessionID, album.LibraryID, album.ID, requestID, details); err != nil {
			return err
		}
	}
	return nil
}

func openSmartAlbumFixture(t *testing.T) smartAlbumFixture {
	t.Helper()
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 12, MinConnections: 0, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	var storeID, libraryID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.stores(backend_key,kind) VALUES($1,'local') RETURNING store_id::text`, "smart-test-store-"+suffix).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	var insertErr error
	if libraryID, insertErr = testsupport.InsertLibraryWithMigrationBinding(ctx, pool, "smart-test-library-"+suffix, "Smart test library", storeID, "", ""); insertErr != nil {
		t.Fatal(insertErr)
	}
	ownerID := insertSmartAlbumUser(t, ctx, pool, "owner", "Smart owner")
	managerID := insertSmartAlbumUser(t, ctx, pool, "manager", "Smart manager")
	contributorID := insertSmartAlbumUser(t, ctx, pool, "contributor", "Smart contributor")
	viewerID := insertSmartAlbumUser(t, ctx, pool, "viewer", "Smart viewer")
	for _, member := range []struct{ userID, role string }{{ownerID, "owner"}, {managerID, "manager"}, {contributorID, "contributor"}, {viewerID, "viewer"}} {
		if _, err := pool.Exec(ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role,created_by) VALUES($1::uuid,$2::uuid,$3,$2::uuid)`, libraryID, member.userID, member.role); err != nil {
			t.Fatal(err)
		}
	}
	return smartAlbumFixture{
		Pool: pool, Library: libraryID,
		Owner: insertSmartAlbumSession(t, ctx, pool, ownerID, "smart-owner-"+suffix), OwnerID: ownerID,
		Manager: insertSmartAlbumSession(t, ctx, pool, managerID, "smart-manager-"+suffix),
		Contrib: insertSmartAlbumSession(t, ctx, pool, contributorID, "smart-contributor-"+suffix),
		Viewer:  insertSmartAlbumSession(t, ctx, pool, viewerID, "smart-viewer-"+suffix), ViewerID: viewerID,
	}
}

func insertSmartAlbumUser(t *testing.T, ctx context.Context, pool *pgxpool.Pool, label, displayName string) string {
	t.Helper()
	var userID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.users(username,display_name) VALUES($1,$2) RETURNING user_id::text`, "smart-"+label+"-"+strconv.FormatInt(time.Now().UnixNano(), 36), displayName).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	return userID
}

func insertSmartAlbumSession(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID, token string) Actor {
	t.Helper()
	csrf := strings.Repeat("a", 64)
	var sessionID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) VALUES($1::uuid,lpad(md5($2),64,'b'),$3,1,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours') RETURNING session_id::text`, userID, token, csrf).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	return Actor{UserID: userID, SessionID: sessionID, CSRFHash: csrf, RequestID: "smart-test-" + token}
}

func assertSmartAlbumCommitFails(t *testing.T, ctx context.Context, pool *pgxpool.Pool, query string, args ...any) {
	t.Helper()
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, query, args...); err != nil {
		return
	}
	if err := tx.Commit(ctx); err == nil {
		t.Fatalf("direct smart-album mutation committed: %s", query)
	}
}
