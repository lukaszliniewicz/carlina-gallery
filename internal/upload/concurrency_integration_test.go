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

func (f inspectionLeaseFixture) destination(t *testing.T) string {
	t.Helper()
	var libraryID string
	if err := f.pool.QueryRow(f.ctx, `SELECT library_id::text FROM carlina.assets WHERE asset_id = $1::uuid`, f.upload.AssetID).Scan(&libraryID); err != nil {
		t.Fatal(err)
	}
	return managedDestinationID(libraryID)
}
