//go:build integration

package upload

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/color"
	"io"
	"io/fs"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestManyUploadsAtOncePostgreSQL(t *testing.T) {
	const files, clients = 300, 12
	fixture := newInspectionLeaseFixture(t)
	destination := fixture.destination(t)

	numbers := make(chan int)
	failures := make(chan error, files)
	var group sync.WaitGroup
	for range clients {
		group.Go(func() {
			for number := range numbers {
				content := uploadPNGFixture(t, color.NRGBA{R: uint8(number), G: uint8(number >> 8), B: 7, A: 255})
				status, err := fixture.uploads.CreateManaged(fixture.ctx, fixture.actor, CreateManagedRequest{
					MaximumBytes:  1 << 20,
					DestinationID: destination, Filename: fmt.Sprintf("photo-%d.png", number), DeclaredMedia: "image/png",
					IdempotencyKey: fmt.Sprintf("many-%d", number), RequestID: fmt.Sprintf("many-%d", number),
				}, bytes.NewReader(content))
				if err != nil || status.State != StateInspecting {
					failures <- fmt.Errorf("upload %d: state %q: %w", number, status.State, err)
				}
			}
		})
	}
	for number := range files {
		numbers <- number
	}
	close(numbers)
	group.Wait()
	close(failures)
	for err := range failures {
		t.Error(err)
	}
}

func TestRefusedUploadKeepsItsReasonPostgreSQL(t *testing.T) {
	fixture := newInspectionLeaseFixture(t)
	request := CreateManagedRequest{
		MaximumBytes:  1 << 20,
		DestinationID: fixture.destination(t), Filename: "notes.png", DeclaredMedia: "image/png",
		IdempotencyKey: "refused", RequestID: "refused",
	}
	for _, attempt := range []string{"first", "second"} {
		_, err := fixture.uploads.CreateManaged(fixture.ctx, fixture.actor, request, strings.NewReader("not a picture"))
		if !errors.Is(err, ErrInvalidContent) {
			t.Fatalf("%s attempt = %v, want ErrInvalidContent", attempt, err)
		}
	}
}

func TestAnUploadThatHasExpiredGoesOnPostgreSQL(t *testing.T) {
	fixture := newInspectionLeaseFixture(t)
	content := uploadPNGFixture(t, color.NRGBA{R: 200, G: 90, B: 7, A: 255})
	request := CreateManagedRequest{
		MaximumBytes:  1 << 20,
		DestinationID: fixture.destination(t), Filename: "late.png", DeclaredMedia: "image/png",
		IdempotencyKey: "late", RequestID: "late",
	}
	half := io.MultiReader(bytes.NewReader(content[:20]), iotest.ErrReader(errors.New("the connection is gone")))
	if _, err := fixture.uploads.Create(fixture.ctx, fixture.actor, request, half); !errors.Is(err, ErrInterrupted) {
		t.Fatalf("half a file = %v, want ErrInterrupted", err)
	}
	if _, err := fixture.pool.Exec(fixture.ctx, `UPDATE carlina.upload_intents SET updated_at = updated_at - interval '25 hours'
		WHERE actor_user_id = $1::uuid`, fixture.actor.User.ID); err != nil {
		t.Fatal(err)
	}
	if ended, err := fixture.uploads.Expire(fixture.ctx); err != nil || ended != 1 {
		t.Fatalf("Expire() = %d, %v; want only the upload that has no photo yet", ended, err)
	}
	status, err := fixture.uploads.CreateManaged(fixture.ctx, fixture.actor, request, bytes.NewReader(content))
	if err != nil || status.State != StateInspecting {
		t.Fatalf("the upload was sent again = %+v, %v", status, err)
	}
}

func TestAnUploadIsLinkedWithItsPhotoLaterPostgreSQL(t *testing.T) {
	fixture := newInspectionLeaseFixture(t)
	before := fixture.upload
	// The gallery has stopped after the photo was there, and before the upload knew it.
	for age, want := range map[string]string{"23 hours": "", "25 hours": before.AssetID} {
		if _, err := fixture.pool.Exec(fixture.ctx, `
			UPDATE carlina.upload_intents SET state = 'receiving', asset_id = NULL, revision_id = NULL, job_id = NULL, byte_length = NULL, sha256 = NULL,
				detected_media_type = NULL, updated_at = clock_timestamp() - $2::interval WHERE upload_id = $1::uuid`, before.UploadID, age); err != nil {
			t.Fatal(err)
		}
		if ended, err := fixture.uploads.Expire(fixture.ctx); err != nil || ended != 0 {
			t.Fatalf("Expire() after %s = %d, %v", age, ended, err)
		}
		after, err := fixture.uploads.Get(fixture.ctx, fixture.actor, before.UploadID)
		if err != nil || after.AssetID != want || want != "" && (after.State != before.State || after.RevisionID != before.RevisionID || after.JobID != before.JobID || after.Bytes != before.Bytes) {
			t.Errorf("after %s the upload is %+v, %v", age, after, err)
		}
	}
}

func TestAllUploadsAreLinkedWithTheirPhotosPostgreSQL(t *testing.T) {
	f := newInspectionLeaseFixture(t)
	other, err := f.uploads.CreateManaged(f.ctx, f.actor, CreateManagedRequest{
		MaximumBytes:  1 << 20,
		DestinationID: f.destination(t), Filename: "other.png", DeclaredMedia: "image/png",
		IdempotencyKey: "other", RequestID: "other",
	}, bytes.NewReader(uploadPNGFixture(t, color.NRGBA{R: 3, G: 90, B: 7, A: 255})))
	if err != nil {
		t.Fatal(err)
	}
	uploads := []Status{f.upload, other}
	testsupport.Exec(t, f.pool, `
		UPDATE carlina.upload_intents SET state = 'receiving', asset_id = NULL, revision_id = NULL, job_id = NULL, byte_length = NULL, sha256 = NULL,
			detected_media_type = NULL, updated_at = clock_timestamp() - interval '25 hours' WHERE upload_id = ANY($1::uuid[])`, []string{f.upload.UploadID, other.UploadID})
	if err := f.uploads.linkPhotos(f.ctx, time.Now().Add(-UnfinishedFor), 1); err != nil {
		t.Fatal(err)
	}
	for _, before := range uploads {
		if after, err := f.uploads.Get(f.ctx, f.actor, before.UploadID); err != nil || after.AssetID != before.AssetID || after.AssetID == "" {
			t.Errorf("the upload is %+v, %v, and was %+v", after, err, before)
		}
	}
}

// The inspection of a photo can end just when its upload is linked with it.
func TestAnUploadKnowsHowTheInspectionHasEndedPostgreSQL(t *testing.T) {
	for name, link := range map[string]func(inspectionLeaseFixture, catalog.IngestResult) error{
		"at once": func(f inspectionLeaseFixture, result catalog.IngestResult) error {
			_, err := f.uploads.recordManagedInspection(f.ctx, preparedIntent{UploadID: f.upload.UploadID}, f.actor, "linked", result)
			return err
		},
		"later": func(f inspectionLeaseFixture, _ catalog.IngestResult) error {
			_, err := f.uploads.Expire(f.ctx)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newInspectionLeaseFixture(t)
			result := catalog.IngestResult{JobID: f.upload.JobID, AssetID: f.upload.AssetID, RevisionID: f.upload.RevisionID, Bytes: f.upload.Bytes, MediaType: "image/png"}
			if err := f.pool.QueryRow(f.ctx, `SELECT library_id::text, sha256 FROM carlina.upload_intents WHERE upload_id = $1::uuid`, f.upload.UploadID).Scan(&result.LibraryID, &result.SHA256); err != nil {
				t.Fatal(err)
			}
			testsupport.Exec(t, f.pool, `
				UPDATE carlina.upload_intents SET state = 'receiving', asset_id = NULL, revision_id = NULL, job_id = NULL, byte_length = NULL, sha256 = NULL,
					detected_media_type = NULL, updated_at = clock_timestamp() - interval '25 hours' WHERE upload_id = $1::uuid`, f.upload.UploadID)
			testsupport.Exec(t, f.pool, `UPDATE carlina.jobs SET failure_count = max_attempts - 1 WHERE job_id = $1::uuid`, f.claimed.ID)

			holder, err := f.pool.Begin(f.ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer holder.Rollback(f.ctx) //nolint:errcheck
			if _, err := holder.Exec(f.ctx, `SELECT FROM carlina.upload_intents WHERE upload_id = $1::uuid FOR UPDATE`, f.upload.UploadID); err != nil {
				t.Fatal(err)
			}
			waiting := func(want int) bool {
				var found int
				if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&found); err != nil {
					t.Fatal(err)
				}
				return found >= want
			}
			linked, inspected := make(chan error, 1), make(chan error, 1)
			go func() { linked <- link(f, result) }()
			for !waiting(1) {
				time.Sleep(5 * time.Millisecond)
			}
			go func() {
				_, err := f.catalog.FailInspection(f.ctx, f.claimed.CurrentLease(), media.InspectionVersion, jobs.Failure{Code: "test.broken", Message: "a broken file"})
				inspected <- err
			}()
			for len(inspected) == 0 && !waiting(2) {
				time.Sleep(5 * time.Millisecond)
			}
			if err := errors.Join(holder.Rollback(f.ctx), <-linked, <-inspected); err != nil {
				t.Fatal(err)
			}
			after, err := f.uploads.Get(f.ctx, f.actor, f.upload.UploadID)
			if err != nil || after.State != StateFailed || after.AssetID != f.upload.AssetID {
				t.Errorf("the upload is %+v, %v", after, err)
			}
		})
	}
}

func TestAFailedUploadKeepsItsCausePostgreSQL(t *testing.T) {
	fixture := newInspectionLeaseFixture(t)
	full := &fs.PathError{Op: "write", Path: "/originals/half", Err: errors.New("no space left on device")}
	uploads, err := NewWithOptions(fixture.pool, brokenIngestor{full}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = uploads.Create(fixture.ctx, fixture.actor, CreateManagedRequest{
		MaximumBytes:  1 << 20,
		DestinationID: fixture.destination(t), Filename: "full.png", DeclaredMedia: "image/png",
		IdempotencyKey: "full", RequestID: "full",
	}, strings.NewReader("a photo"))
	if !errors.Is(err, ErrFailed) || !errors.Is(err, full) {
		t.Fatalf("Create() = %v, want ErrFailed with its cause", err)
	}
}

type brokenIngestor struct{ err error }

func (brokenIngestor) BackendKey() string { return "broken" }

func (ingestor brokenIngestor) Ingest(context.Context, catalog.UploadRequest, io.Reader) (catalog.IngestResult, error) {
	return catalog.IngestResult{}, ingestor.err
}

func (f inspectionLeaseFixture) destination(t *testing.T) string {
	t.Helper()
	var libraryID string
	if err := f.pool.QueryRow(f.ctx, `SELECT library_id::text FROM carlina.assets WHERE asset_id = $1::uuid`, f.upload.AssetID).Scan(&libraryID); err != nil {
		t.Fatal(err)
	}
	return managedDestinationID(libraryID)
}
