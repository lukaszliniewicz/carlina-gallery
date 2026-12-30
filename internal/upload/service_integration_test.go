//go:build integration

package upload

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photos"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestManagedBrowserUploadIntentsAgainstPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 8, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	catalogRepository, err := catalog.New(pool)
	if err != nil {
		t.Fatal(err)
	}
	storeKey := "upload.originals." + suffix
	var storeID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.stores (backend_key, kind)
		VALUES ($1, 'local') RETURNING store_id::text`, storeKey).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	libraryID, err := testsupport.InsertLibrary(ctx, pool,
		"upload."+suffix, "Upload integration", storeID, "")
	if err != nil {
		t.Fatal(err)
	}
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "originals"))
	if err != nil {
		t.Fatal(err)
	}
	ingestor, err := catalog.NewIngestor(catalogRepository, store)
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewWithOptions(pool, ingestor, Options{})
	if err != nil {
		t.Fatal(err)
	}

	owner := insertUploadUserSession(t, ctx, pool, "owner."+suffix, 1, false)
	contributor := insertUploadUserSession(t, ctx, pool, "contributor."+suffix, 2, false)
	viewer := insertUploadUserSession(t, ctx, pool, "viewer."+suffix, 3, false)
	outsider := insertUploadUserSession(t, ctx, pool, "outsider."+suffix, 4, false)
	expired := insertUploadUserSession(t, ctx, pool, "expired."+suffix, 5, true)
	for userID, role := range map[string]string{
		owner.User.ID:       "owner",
		contributor.User.ID: "contributor",
		viewer.User.ID:      "viewer",
	} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO carlina.library_memberships
				(library_id, user_id, role, state, location_precision, membership_revision, created_by)
			VALUES ($1::uuid, $2::uuid, $3, 'active', 'exact', 1, $2::uuid)`,
			libraryID, userID, role); err != nil {
			t.Fatal(err)
		}
	}

	ownerDestinations, err := service.ListDestinations(ctx, owner)
	if err != nil || len(ownerDestinations) != 1 {
		t.Fatalf("ListDestinations(owner) = %+v, %v", ownerDestinations, err)
	}
	if destination := ownerDestinations[0]; destination.Library != libraryID || destination.Folder != "" {
		t.Fatalf("managed destination = %+v", destination)
	}
	viewerDestinations, err := service.ListDestinations(ctx, viewer)
	if err != nil || len(viewerDestinations) != 0 {
		t.Fatalf("ListDestinations(viewer) = %+v, %v", viewerDestinations, err)
	}
	if _, err := service.ListDestinations(ctx, expired); !errors.Is(err, ErrForbidden) {
		t.Fatalf("ListDestinations(expired) error = %v, want ErrForbidden", err)
	}

	firstBytes := uploadPNGFixture(t, color.NRGBA{R: 40, G: 120, B: 210, A: 255})
	request := CreateManagedRequest{
		MaximumBytes:  1 << 20,
		DestinationID: managedDestinationID(libraryID), Filename: "upload.png", DeclaredMedia: "image/png",
		IdempotencyKey: "upload-first", RequestID: "upload-integration-first",
	}
	first, err := service.CreateManaged(ctx, owner, request, bytes.NewReader(firstBytes))
	if err != nil || first.State != StateInspecting || first.UploadID == "" || first.JobID == "" || first.AssetID == "" ||
		first.RevisionID == "" || first.Bytes != int64(len(firstBytes)) || first.MediaType != "image/png" || first.Filename != "upload.png" {
		t.Fatalf("CreateManaged(first) = %+v, %v", first, err)
	}

	replay, err := service.CreateManaged(ctx, owner, request, bytes.NewReader(firstBytes))
	if err != nil || replay.UploadID != first.UploadID || replay.AssetID != first.AssetID || replay.JobID != first.JobID ||
		!replay.CreatedAt.Equal(first.CreatedAt) {
		t.Fatalf("CreateManaged(replay) = %+v, %v", replay, err)
	}
	changed := uploadPNGFixture(t, color.NRGBA{R: 210, G: 30, B: 20, A: 255})
	if _, err := service.CreateManaged(ctx, owner, request, bytes.NewReader(changed)); !errors.Is(err, ErrConflict) {
		t.Fatalf("CreateManaged(byte conflict) error = %v, want ErrConflict", err)
	}
	metadataConflict := request
	metadataConflict.Filename = "other.png"
	if _, err := service.CreateManaged(ctx, owner, metadataConflict, bytes.NewReader(firstBytes)); !errors.Is(err, ErrConflict) {
		t.Fatalf("CreateManaged(metadata conflict) error = %v, want ErrConflict", err)
	}

	polled, err := service.Get(ctx, owner, first.UploadID)
	if err != nil || polled.UploadID != first.UploadID || polled.State != StateInspecting || polled.AssetID != first.AssetID {
		t.Fatalf("Get(owner) = %+v, %v", polled, err)
	}
	if _, err := service.Get(ctx, outsider, first.UploadID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get(outsider) error = %v, want ErrNotFound", err)
	}
	wrongUserForSession := owner
	wrongUserForSession.User.ID = outsider.User.ID
	if _, err := service.Get(ctx, wrongUserForSession, first.UploadID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("Get(session mismatch) error = %v, want ErrForbidden", err)
	}
	if _, err := service.Cancel(ctx, owner, first.UploadID, "upload-integration-cancel"); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("Cancel(inspecting) error = %v, want ErrUnsupported", err)
	}
	readyRaceService, err := NewWithOptions(pool, &readyRacingIngestor{delegate: ingestor, pool: pool}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	ready, err := readyRaceService.CreateManaged(ctx, owner, request, bytes.NewReader(firstBytes))
	if err != nil || ready.State != StateReady || ready.UploadID != first.UploadID {
		t.Fatalf("CreateManaged(ready race) = %+v, %v", ready, err)
	}
	polledReady, err := service.Get(ctx, owner, first.UploadID)
	if err != nil || polledReady.State != StateReady {
		t.Fatalf("Get(ready) = %+v, %v", polledReady, err)
	}
	replayedReady, err := service.CreateManaged(ctx, owner, request, bytes.NewReader(firstBytes))
	if err != nil || replayedReady.State != StateReady || replayedReady.UploadID != first.UploadID ||
		replayedReady.RevisionID != first.RevisionID {
		t.Fatalf("CreateManaged(replay after ready) = %+v, %v", replayedReady, err)
	}

	if _, err := service.CreateManaged(ctx, viewer, CreateManagedRequest{
		MaximumBytes:  1 << 20,
		DestinationID: managedDestinationID(libraryID), Filename: "viewer.png", DeclaredMedia: "image/png", IdempotencyKey: "viewer-first",
	}, bytes.NewReader(firstBytes)); !errors.Is(err, ErrForbidden) {
		t.Fatalf("CreateManaged(viewer) error = %v, want ErrForbidden", err)
	}
	contributorRequest := request
	contributorRequest.IdempotencyKey = "contributor-first"
	contributorRequest.RequestID = "upload-integration-contributor"
	if _, err := service.CreateManaged(ctx, contributor, contributorRequest, bytes.NewReader(firstBytes)); err != nil {
		t.Fatalf("CreateManaged(contributor) error = %v", err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.library_memberships
		SET state = 'revoked', membership_revision = membership_revision + 1,
			revoked_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE library_id = $1::uuid AND user_id = $2::uuid`, libraryID, contributor.User.ID); err != nil {
		t.Fatal(err)
	}
	contributorRequest.IdempotencyKey = "contributor-revoked"
	if _, err := service.CreateManaged(ctx, contributor, contributorRequest, bytes.NewReader(firstBytes)); !errors.Is(err, ErrForbidden) {
		t.Fatalf("CreateManaged(revoked contributor) error = %v, want ErrForbidden", err)
	}
	if _, err := service.CreateManaged(ctx, expired, CreateManagedRequest{
		MaximumBytes:  1 << 20,
		DestinationID: managedDestinationID(libraryID), Filename: "expired.png", DeclaredMedia: "image/png", IdempotencyKey: "expired-first",
	}, bytes.NewReader(firstBytes)); !errors.Is(err, ErrForbidden) {
		t.Fatalf("CreateManaged(expired) error = %v, want ErrForbidden", err)
	}

	var revision, accepted, replayed, enqueued int
	var details string
	err = pool.QueryRow(ctx, `
		SELECT
			(SELECT membership_revision FROM carlina.upload_intents WHERE upload_id = $1::uuid),
			(SELECT count(*) FROM carlina.audit_events WHERE subject_id = $1::text AND event_type = 'upload.intent_accepted'),
			(SELECT count(*) FROM carlina.audit_events WHERE subject_id = $1::text AND event_type = 'upload.intent_replayed'),
			(SELECT count(*) FROM carlina.audit_events WHERE subject_id = $1::text AND event_type = 'upload.inspection_enqueued'),
			(SELECT details::text FROM carlina.audit_events WHERE subject_id = $1::text AND event_type = 'upload.intent_accepted' LIMIT 1)`,
		first.UploadID).Scan(&revision, &accepted, &replayed, &enqueued, &details)
	if err != nil {
		t.Fatal(err)
	}
	if revision != 1 || accepted != 1 || replayed < 2 || enqueued < 2 ||
		bytes.Contains([]byte(details), []byte("object_key")) || bytes.Contains([]byte(details), []byte("sha256")) {
		t.Fatalf("upload audit = revision %d accepted %d replayed %d enqueued %d details %s", revision, accepted, replayed, enqueued, details)
	}

	var connectorID, bindingID string
	serverURL := "https://upload-" + suffix + ".invalid"
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = transaction.Rollback(ctx) }()
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.connector_accounts
			(user_id, provider, server_url, external_subject, login_name)
		VALUES ($1::uuid, 'nextcloud', $2, $3, $3)
		RETURNING connector_account_id::text`, owner.User.ID, serverURL, "upload-owner-"+suffix).Scan(&connectorID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.source_grants (connector_account_id, library_id, root_path)
		VALUES ($1::uuid, $2::uuid, '/Photos') RETURNING source_grant_id::text`,
		connectorID, libraryID).Scan(&bindingID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	publicationState := &integrationNextcloudPublicationState{}
	remoteAuthority := &nextcloudUploadAuthorityFake{target: source.UploadTarget{
		DestinationID:   DestinationKindNextcloudDAV + ":" + bindingID,
		SourceBindingID: bindingID, LibraryID: libraryID, RelativeChild: "/", Filename: "remote.png",
		ParentPath: "/Photos", FinalPath: "/Photos/remote.png",
	}, publishErr: nextcloud.ErrDAVUploadPending, reconcileErr: source.ErrRemote,
		publication: source.NewIntegrationNextcloudPublication(func(callbackContext context.Context, tx pgx.Tx) error {
			publicationState.calls++
			if publicationState.uploadID != "" {
				var state, outcome string
				if err := tx.QueryRow(callbackContext, `
					SELECT state, remote_outcome
					FROM carlina.upload_intents WHERE upload_id = $1::uuid`, publicationState.uploadID).
					Scan(&state, &outcome); err != nil {
					return err
				}
				publicationState.beforeStates = append(publicationState.beforeStates, state+"/"+outcome)
			}
			if publicationState.stale {
				return source.ErrRemote
			}
			return nil
		})}
	remoteAuthority.destinations = []source.UploadDestination{{
		LibraryID: libraryID, LibraryName: "Upload integration",
	}}
	spoolDirectory := filepath.Join(t.TempDir(), "remote-spool")
	spool, err := NewSpool(spoolDirectory)
	if err != nil {
		t.Fatal(err)
	}
	remoteService, err := NewWithOptions(pool, ingestor, Options{
		Nextcloud: remoteAuthority, Spool: spool, ChunkThreshold: 5 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	remoteRequest := CreateRequest{
		MaximumBytes:  1 << 20,
		DestinationID: remoteAuthority.target.DestinationID, RelativeChild: "/", Filename: "remote.png",
		DeclaredMedia: "image/png", IdempotencyKey: "remote-upload", RequestID: "remote-upload-first",
		ContentLength: int64(len(firstBytes)),
	}
	pending, err := remoteService.Create(ctx, owner, remoteRequest, bytes.NewReader(firstBytes))
	if !errors.Is(err, ErrFailed) || pending.State != StatePublishing || remoteAuthority.publishCalls != 1 ||
		remoteAuthority.lastPublish.Resume {
		t.Fatalf("Create(remote pending) = %+v, %v; calls=%d request=%+v", pending, err,
			remoteAuthority.publishCalls, remoteAuthority.lastPublish)
	}
	publicationState.uploadID = pending.UploadID
	remoteAuthority.publishErr = nil
	publicationState.stale = true
	resumed, err := remoteService.Create(ctx, owner, remoteRequest, bytes.NewReader(firstBytes))
	if !errors.Is(err, ErrFailed) || resumed.UploadID != "" || resumed.State != "" ||
		remoteAuthority.publishCalls != 2 || !remoteAuthority.lastPublish.Resume || remoteAuthority.reconcileCalls != 0 {
		t.Fatalf("Create(remote resume) = %+v, %v; publish=%d request=%+v reconcile=%d", resumed, err,
			remoteAuthority.publishCalls, remoteAuthority.lastPublish, remoteAuthority.reconcileCalls)
	}
	stillPublishing, err := remoteService.Get(ctx, owner, pending.UploadID)
	if err != nil || stillPublishing.State != StatePublishing || remoteAuthority.publishCalls != 2 {
		t.Fatalf("stale publication capability changed durable intent = %+v, %v; publish=%d",
			stillPublishing, err, remoteAuthority.publishCalls)
	}
	var remoteOutcome string
	if err := pool.QueryRow(ctx, `SELECT remote_outcome FROM carlina.upload_intents WHERE upload_id = $1::uuid`,
		pending.UploadID).Scan(&remoteOutcome); err != nil {
		t.Fatal(err)
	}
	if remoteOutcome != "pending" {
		t.Fatalf("stale publication capability recorded remote outcome %q, want pending", remoteOutcome)
	}
	publicationState.stale = false
	resumed, err = remoteService.Create(ctx, owner, remoteRequest, bytes.NewReader(firstBytes))
	if !errors.Is(err, ErrFailed) || resumed.UploadID != pending.UploadID || resumed.State != StateReconciling ||
		remoteAuthority.publishCalls != 3 || !remoteAuthority.lastPublish.Resume || remoteAuthority.reconcileCalls != 1 {
		t.Fatalf("Create(remote retry) = %+v, %v; publish=%d request=%+v reconcile=%d", resumed, err,
			remoteAuthority.publishCalls, remoteAuthority.lastPublish, remoteAuthority.reconcileCalls)
	}
	if publicationState.calls != 2 {
		t.Fatalf("verified publication callback calls = %d, want 2", publicationState.calls)
	}
	if len(publicationState.beforeStates) < 2 || publicationState.beforeStates[0] != "publishing/pending" ||
		publicationState.beforeStates[1] != "publishing/pending" {
		t.Fatalf("verified publication observed states = %v, want two publishing/pending observations",
			publicationState.beforeStates)
	}
	changedRemote := append([]byte(nil), firstBytes...)
	changedRemote[len(changedRemote)-1] ^= 0xff
	if _, err := remoteService.Create(ctx, owner, remoteRequest, bytes.NewReader(changedRemote)); !errors.Is(err, ErrConflict) {
		t.Fatalf("Create(remote byte conflict) = %v", err)
	}
	stillPending, err := remoteService.Get(ctx, owner, pending.UploadID)
	if err != nil || stillPending.State != StateReconciling || remoteAuthority.publishCalls != 3 {
		t.Fatalf("remote conflict mutated durable intent = %+v, %v; publish=%d", stillPending, err,
			remoteAuthority.publishCalls)
	}

	remoteAuthority.publishErr = nextcloud.ErrDAVConflict
	conflictRequest := remoteRequest
	conflictRequest.IdempotencyKey = "remote-upload-conflict"
	conflictRequest.RequestID = "remote-upload-conflict-first"
	conflicted, err := remoteService.Create(ctx, owner, conflictRequest, bytes.NewReader(firstBytes))
	if !errors.Is(err, ErrConflict) || conflicted.State != StateConflict {
		t.Fatalf("Create(remote conflict) = %+v, %v", conflicted, err)
	}
	statusJSON, err := json.Marshal(conflicted)
	if err != nil || bytes.Contains(statusJSON, []byte("failure_code")) {
		t.Fatalf("browser upload status exposed private failure code: %s (%v)", statusJSON, err)
	}
	var failureCode, remoteConflictOutcome, auditDetails string
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(failure_code, ''), remote_outcome, COALESCE((
			SELECT details->>'failure_code'
			FROM carlina.audit_events
			WHERE subject_id = $1::text AND event_type = 'upload.intent_conflicted'
			ORDER BY created_at DESC LIMIT 1), '')
		FROM carlina.upload_intents WHERE upload_id = $1::uuid`, conflicted.UploadID).Scan(&failureCode,
		&remoteConflictOutcome, &auditDetails); err != nil {
		t.Fatal(err)
	}
	if failureCode != "" || remoteConflictOutcome != "conflict" || auditDetails != "nextcloud.upload.conflict.targeted_reconcile" {
		t.Fatalf("remote conflict row code = %q outcome = %q audit = %q", failureCode, remoteConflictOutcome, auditDetails)
	}

	publicationState.stale = true
	failedCarrierRequest := remoteRequest
	failedCarrierRequest.IdempotencyKey = "remote-upload-stale-conflict"
	failedCarrierRequest.RequestID = "remote-upload-stale-conflict-first"
	failedCarrier, err := remoteService.Create(ctx, owner, failedCarrierRequest, bytes.NewReader(firstBytes))
	if !errors.Is(err, ErrFailed) || failedCarrier != (Status{}) || remoteAuthority.publishCalls != 5 {
		t.Fatalf("Create(remote stale conflict) = %+v, %v; publish=%d", failedCarrier, err,
			remoteAuthority.publishCalls)
	}
	var failedCarrierState, failedCarrierOutcome string
	if err := pool.QueryRow(ctx, `
		SELECT state, remote_outcome
		FROM carlina.upload_intents
		WHERE actor_user_id = $1::uuid AND idempotency_key = $2`, owner.User.ID,
		failedCarrierRequest.IdempotencyKey).Scan(&failedCarrierState, &failedCarrierOutcome); err != nil {
		t.Fatal(err)
	}
	if failedCarrierState != StatePublishing || failedCarrierOutcome != "pending" || publicationState.calls != 4 {
		t.Fatalf("stale conflict carrier wrote state=%q outcome=%q callbacks=%d; want publishing/pending/4",
			failedCarrierState, failedCarrierOutcome, publicationState.calls)
	}

	publicationState.stale = false
	publication := remoteAuthority.publication
	remoteAuthority.publication = source.NextcloudPublication{}
	missingCarrierRequest := remoteRequest
	missingCarrierRequest.IdempotencyKey = "remote-upload-missing-carrier"
	missingCarrierRequest.RequestID = "remote-upload-missing-carrier-first"
	missingCarrier, err := remoteService.Create(ctx, owner, missingCarrierRequest, bytes.NewReader(firstBytes))
	if !errors.Is(err, ErrConflict) || missingCarrier.State != StatePublishing || remoteAuthority.publishCalls != 6 {
		t.Fatalf("Create(remote missing conflict carrier) = %+v, %v; publish=%d", missingCarrier, err,
			remoteAuthority.publishCalls)
	}
	var missingCarrierState, missingCarrierOutcome string
	if err := pool.QueryRow(ctx, `
		SELECT state, remote_outcome
		FROM carlina.upload_intents
		WHERE actor_user_id = $1::uuid AND idempotency_key = $2`, owner.User.ID,
		missingCarrierRequest.IdempotencyKey).Scan(&missingCarrierState, &missingCarrierOutcome); err != nil {
		t.Fatal(err)
	}
	if missingCarrierState != StatePublishing || missingCarrierOutcome != "pending" || publicationState.calls != 4 {
		t.Fatalf("missing conflict carrier wrote state=%q outcome=%q callbacks=%d; want publishing/pending/4",
			missingCarrierState, missingCarrierOutcome, publicationState.calls)
	}

	// Nextcloud took the first upload, but the gallery could not record it. When
	// the browser tries again, the file is gone, so nothing can finish it any more.
	files := func() (number int) {
		if err := filepath.WalkDir(spoolDirectory, func(_ string, entry fs.DirEntry, err error) error {
			if err == nil && entry.Type().IsRegular() {
				number++
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return number
	}
	before := files()
	remoteAuthority.publication, remoteAuthority.publishErr = publication, nil
	remoteAuthority.reconcileErr = source.ErrChanged
	// By then, the gallery had begun to import it.
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			UPDATE carlina.upload_intents SET source_object_id = gen_random_uuid(), materialization_id = gen_random_uuid()
			WHERE upload_id = $1::uuid`, pending.UploadID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// Whoever may not upload any more changes nothing, also if that ends in the meantime.
	for _, right := range [][2]string{
		{`UPDATE carlina.users SET auth_revision = auth_revision + 1 WHERE user_id = $1::uuid`,
			`UPDATE carlina.users SET auth_revision = auth_revision - 1 WHERE user_id = $1::uuid`},
		{`UPDATE carlina.library_memberships SET role = 'viewer' WHERE user_id = $1::uuid`,
			`UPDATE carlina.library_memberships SET role = 'owner' WHERE user_id = $1::uuid`},
	} {
		remoteAuthority.beforeReconcile = func() {
			if _, err := pool.Exec(ctx, right[0], owner.User.ID); err != nil {
				t.Error(err)
			}
		}
		_, err := remoteService.Create(ctx, owner, remoteRequest, bytes.NewReader(firstBytes))
		if _, back := pool.Exec(ctx, right[1], owner.User.ID); back != nil {
			t.Fatal(back)
		}
		still, getErr := remoteService.Get(ctx, owner, pending.UploadID)
		if !errors.Is(err, ErrForbidden) || getErr != nil || still.State != StateReconciling || files() != before {
			t.Fatalf("without %q: %v, and the upload is %+v, %v", right[0], err, still, getErr)
		}
	}
	remoteAuthority.beforeReconcile = nil
	gone, err := remoteService.Create(ctx, owner, remoteRequest, bytes.NewReader(firstBytes))
	if !errors.Is(err, ErrConflict) || gone.UploadID != pending.UploadID || gone.State != StateConflict {
		t.Fatalf("Create(remote gone) = %+v, %v", gone, err)
	}
	if after := files(); after != before-1 {
		t.Fatalf("%d temporary files are left of %d", after, before)
	}

	// Three uploads are not finished now: two have perhaps not arrived in
	// Nextcloud, and one has.
	remoteAuthority.reconcileErr = source.ErrRemote
	arrivedRequest := remoteRequest
	arrivedRequest.IdempotencyKey = "remote-upload-arrived"
	arrived, err := remoteService.Create(ctx, owner, arrivedRequest, bytes.NewReader(firstBytes))
	if !errors.Is(err, ErrFailed) || arrived.State != StateReconciling {
		t.Fatalf("Create(remote arrived) = %+v, %v", arrived, err)
	}
	if ended, err := remoteService.Expire(ctx); err != nil || ended != 0 || files() != 3 {
		t.Fatalf("Expire(new) = %d, %v; %d files are left", ended, err, files())
	}
	yesterday := time.Now().Add(-UnfinishedFor - time.Minute)
	if _, err := pool.Exec(ctx, `UPDATE carlina.upload_intents SET updated_at = $2 WHERE actor_user_id = $1::uuid`, owner.User.ID, yesterday); err != nil {
		t.Fatal(err)
	}
	if err := filepath.WalkDir(spoolDirectory, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		return os.Chtimes(path, yesterday, yesterday)
	}); err != nil {
		t.Fatal(err)
	}
	if ended, err := remoteService.Expire(ctx); err != nil || ended < 3 || files() != 0 {
		t.Fatalf("Expire(old) = %d, %v; %d files are left", ended, err, files())
	}
	for id, want := range map[string]string{missingCarrier.UploadID: StateFailed, arrived.UploadID: StateFailed, gone.UploadID: StateConflict, first.UploadID: StateReady} {
		if status, err := remoteService.Get(ctx, owner, id); err != nil || status.State != want {
			t.Fatalf("an old upload = %+v, %v; want %s", status, err, want)
		}
	}
	// The page may still be open and send the files again. Without the folder, nothing goes on.
	published := remoteAuthority.publishCalls
	for _, right := range [][2]string{
		{`UPDATE carlina.source_grants SET state = 'revoked', revoked_at = clock_timestamp() WHERE source_grant_id = $1::uuid`,
			`UPDATE carlina.source_grants SET state = 'active', revoked_at = NULL WHERE source_grant_id = $1::uuid`},
		{`UPDATE carlina.source_bindings SET state = 'revoked' WHERE source_binding_id = $1::uuid`,
			`UPDATE carlina.source_bindings SET state = 'active' WHERE source_binding_id = $1::uuid`},
	} {
		withoutTriggers := func(statement string) {
			t.Helper()
			if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
					return err
				}
				_, err := tx.Exec(ctx, statement, bindingID)
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		withoutTriggers(right[0])
		_, err := remoteService.Create(ctx, owner, arrivedRequest, bytes.NewReader(firstBytes))
		withoutTriggers(right[1])
		if still, getErr := remoteService.Get(ctx, owner, arrived.UploadID); !errors.Is(err, ErrForbidden) || getErr != nil || still.State != StateFailed {
			t.Fatalf("after %q: %v, and the upload is %+v, %v", right[0], err, still, getErr)
		}
	}
	for _, request := range []CreateRequest{arrivedRequest, missingCarrierRequest} {
		again, err := remoteService.Create(ctx, owner, request, bytes.NewReader(firstBytes))
		if !errors.Is(err, ErrFailed) || again.State != StateReconciling {
			t.Fatalf("Create(%s again) = %+v, %v", request.IdempotencyKey, again, err)
		}
	}
	if remoteAuthority.publishCalls != published+1 || !remoteAuthority.lastPublish.Resume {
		t.Fatalf("%d files were sent to Nextcloud again, want only the one that may not have arrived", remoteAuthority.publishCalls-published)
	}
	if ended, err := remoteService.Expire(ctx); err != nil || ended != 0 || files() != 2 {
		t.Fatalf("Expire(sent again) = %d, %v; %d files are left", ended, err, files())
	}
}

type integrationNextcloudPublicationState struct {
	uploadID     string
	beforeStates []string
	stale        bool
	calls        int
}

type nextcloudUploadAuthorityFake struct {
	destinations []source.UploadDestination
	target       source.UploadTarget
	publishErr   error
	reconcileErr error
	// beforeReconcile is what happens while Nextcloud is asked.
	beforeReconcile func()
	publication     source.NextcloudPublication
	lastPublish     source.NextcloudUploadPublishRequest
	publishCalls    int
	reconcileCalls  int
}

func (fake *nextcloudUploadAuthorityFake) ListNextcloudUploadDestinations(context.Context,
	identity.Session,
) ([]source.UploadDestination, error) {
	return append([]source.UploadDestination(nil), fake.destinations...), nil
}

func (fake *nextcloudUploadAuthorityFake) UploadFolder(context.Context, identity.Session, string, string) (source.UploadTargetInput, error) {
	return source.UploadTargetInput{DestinationID: fake.target.DestinationID, RelativeChild: fake.target.RelativeChild}, nil
}

func (fake *nextcloudUploadAuthorityFake) ResolveNextcloudUploadTarget(_ context.Context, _ identity.Session,
	input source.UploadTargetInput,
) (source.UploadTarget, error) {
	if input.DestinationID != fake.target.DestinationID || input.RelativeChild != fake.target.RelativeChild ||
		input.Filename != fake.target.Filename {
		return source.UploadTarget{}, source.ErrInvalidInput
	}
	return fake.target, nil
}

func (fake *nextcloudUploadAuthorityFake) PublishNextcloudUpload(_ context.Context, _ identity.Session,
	_ source.UploadTarget, request source.NextcloudUploadPublishRequest,
) (source.VerifiedNextcloudUploadObject, error) {
	fake.publishCalls++
	fake.lastPublish = request
	if fake.publishErr != nil {
		return source.VerifiedNextcloudUploadObject{Publication: fake.publication}, fake.publishErr
	}
	if _, err := io.Copy(io.Discard, request.Content); err != nil {
		return source.VerifiedNextcloudUploadObject{}, err
	}
	return source.VerifiedNextcloudUploadObject{
		Path: fake.target.FinalPath, FileID: "remote-file", ETag: `"remote-v1"`,
		Bytes: request.Bytes, MediaType: request.MediaType, Publication: fake.publication,
	}, nil
}

func (fake *nextcloudUploadAuthorityFake) ReconcileUploadedNextcloudObject(_ context.Context, _ identity.Session,
	_ source.UploadTarget, _ source.VerifiedNextcloudUploadObject, _ string,
) (source.UploadReconcileResult, error) {
	fake.reconcileCalls++
	if fake.beforeReconcile != nil {
		fake.beforeReconcile()
	}
	if errors.Is(fake.reconcileErr, source.ErrChanged) {
		return source.UploadReconcileResult{Publication: fake.publication}, fake.reconcileErr
	}
	return source.UploadReconcileResult{}, fake.reconcileErr
}

type readyRacingIngestor struct {
	delegate *catalog.Ingestor
	pool     *pgxpool.Pool
}

func (ingestor *readyRacingIngestor) BackendKey() string { return ingestor.delegate.BackendKey() }

func (ingestor *readyRacingIngestor) Ingest(ctx context.Context, request catalog.UploadRequest,
	source io.Reader,
) (catalog.IngestResult, error) {
	result, err := ingestor.delegate.Ingest(ctx, request, source)
	if err != nil {
		return catalog.IngestResult{}, err
	}
	return result, pgx.BeginFunc(ctx, ingestor.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			UPDATE carlina.asset_revisions
			SET state = 'ready', source_width = 2, source_height = 2,
				width = 2, height = 2, orientation = 1,
				inspection_version = 'upload.integration.v1', inspected_at = clock_timestamp()
			WHERE revision_id = $1::uuid AND state = 'pending_metadata'`, result.RevisionID); err != nil {
			return err
		}
		return photos.Refresh(ctx, tx, []string{result.AssetID})
	})
}

func insertUploadUserSession(t *testing.T, ctx context.Context, pool *pgxpool.Pool, username string, seed int, expired bool) identity.Session {
	t.Helper()
	var userID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name)
		VALUES ($1, $2) RETURNING user_id::text`, username, "Upload "+username).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	createdAt := now
	idleExpiry := now.Add(time.Hour)
	absoluteExpiry := now.Add(2 * time.Hour)
	if expired {
		createdAt = now.Add(-2 * time.Hour)
		idleExpiry = now.Add(-time.Minute)
		absoluteExpiry = now.Add(-30 * time.Second)
	}
	tokenHash := fmt.Sprintf("%x", sha256.Sum256([]byte("token:"+username+":"+strconv.Itoa(seed))))
	csrfHash := fmt.Sprintf("%x", sha256.Sum256([]byte("csrf:"+username+":"+strconv.Itoa(seed))))
	var sessionID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.sessions (
			user_id, token_hash, csrf_hash, auth_revision, client_label,
			created_at, last_seen_at, rotated_at, idle_expires_at, absolute_expires_at
		)
		VALUES ($1::uuid, $2, $3, 1, 'upload integration', $4, $4, $4, $5, $6)
		RETURNING session_id::text`, userID, tokenHash, csrfHash,
		createdAt, idleExpiry, absoluteExpiry).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	return identity.Session{ID: sessionID, User: identity.User{ID: userID}}
}

func uploadPNGFixture(t *testing.T, fill color.NRGBA) []byte {
	t.Helper()
	imageValue := image.NewNRGBA(image.Rect(0, 0, 2, 2))
	for y := 0; y < 2; y++ {
		for x := 0; x < 2; x++ {
			imageValue.SetNRGBA(x, y, fill)
		}
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, imageValue); err != nil {
		t.Fatal(err)
	}
	return encoded.Bytes()
}
