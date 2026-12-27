//go:build integration

package upload

import (
	"bytes"
	"errors"
	"fmt"
	"image/color"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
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
	if _, err := fixture.uploads.CreateManaged(fixture.ctx, fixture.actor, request, iotest.ErrReader(errors.New("the connection is gone"))); err == nil {
		t.Fatal("half a file was taken")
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

func (f inspectionLeaseFixture) destination(t *testing.T) string {
	t.Helper()
	var libraryID string
	if err := f.pool.QueryRow(f.ctx, `SELECT library_id::text FROM carlina.assets WHERE asset_id = $1::uuid`, f.upload.AssetID).Scan(&libraryID); err != nil {
		t.Fatal(err)
	}
	return managedDestinationID(libraryID)
}
