//go:build integration

package catalog

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestSourceInputMaterializerBatchFailureFallsBackWithoutReleasingMalformedInputPostgreSQL(t *testing.T) {
	ctx, pool := openSourceInputMaterializerDatabase(t)
	suffix := "reclaim-batch-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	backendKey := "catalog.source-input-batch." + suffix
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, backendKey)
	root := filepath.Join(t.TempDir(), "objects")
	store, err := storage.NewLocalStore(backendKey, root)
	if err != nil {
		t.Fatal(err)
	}
	queue, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewWithJobs(pool, queue)
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("owned input bytes for batch reclamation")
	byteCount := int64(len(data))
	materializer, err := NewSourceInputMaterializer(repository, store)
	if err != nil {
		t.Fatal(err)
	}
	if err := testsupport.SaveImportLimits(ctx, pool, byteCount, 2*byteCount); err != nil {
		t.Fatal(err)
	}
	if err := repository.RegisterSourceInputBudget(ctx, backendKey); err != nil {
		t.Fatal(err)
	}
	managedKey, previewKey := sourceInputMaterializerSentinelKeys(t, ctx, pool, fixture)
	managedBytes, previewBytes := []byte("retained managed original"), []byte("retained preview")
	writeSourceInputMaterializerSentinel(t, ctx, store, managedKey, managedBytes)
	writeSourceInputMaterializerSentinel(t, ctx, store, previewKey, previewBytes)
	reservations := make([]SourceInputReservation, 0, 2)
	for index := range 2 {
		producer, err := enqueueSourceInputMaterializerJob(t, ctx, pool, queue,
			suffix+strconv.Itoa(index), "source.materialize", "source-input-batch-producer-"+strconv.Itoa(index))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cleanupContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			current, err := queue.Get(cleanupContext, producer.ID)
			if err == nil && current.State == jobs.StateRunning {
				if _, err := queue.Fail(cleanupContext, current.CurrentLease(), jobs.Failure{
					Code: "source.test_cleanup", Message: "synthetic source-input fixture cleanup", Retryable: false,
				}); err != nil {
					t.Errorf("terminate owned batch-reclamation fixture producer: %v", err)
				}
			}
		})
		reservation, err := repository.ReserveSourceInput(ctx, producer.CurrentLease(), backendKey, byteCount)
		if err != nil {
			t.Fatal(err)
		}
		stage, err := store.StageSourceInput(ctx, reservation.InputID, bytes.NewReader(data), byteCount)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.CommitSourceInput(ctx, reservation.InputID, stage); err != nil {
			t.Fatal(err)
		}
		// A committed but not yet catalog-published input is a normal crash
		// boundary. A terminal producer leaves the staging reservation eligible.
		if failed, err := queue.Fail(ctx, producer.CurrentLease(), jobs.Failure{
			Code: "source.test_abandoned", Message: "synthetic producer abandoned its unpublished input", Retryable: false,
		}); err != nil || failed.State != jobs.StateDead {
			t.Fatalf("terminate owned producer: state=%s error=%v", failed.State, err)
		}
		reservations = append(reservations, reservation)
	}
	sort.Slice(reservations, func(left, right int) bool { return reservations[left].InputID < reservations[right].InputID })
	// Claims are ordered by input ID. Put the unknown file on the second so
	// the first input's bytes and directory have already been removed on failure.
	unknown := filepath.Join(root, filepath.FromSlash(filepath.Dir(reservations[1].ObjectKey)), "owned-batch-test-unknown")
	unknownBytes := []byte("only this test may remove this unknown entry")
	if err := os.WriteFile(unknown, unknownBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if reclaimed, err := materializer.Reclaim(ctx); reclaimed != 1 || err == nil {
		t.Fatalf("failed batch fallback reclaimed=%d error=%v, want only the healthy peer and an error", reclaimed, err)
	}
	if _, err := store.Stat(ctx, reservations[0].ObjectKey); !errors.Is(err, storage.ErrObjectNotFound) {
		t.Fatalf("first batch input was not removed before the second failed: %v", err)
	}
	if contents, err := os.ReadFile(unknown); err != nil || !bytes.Equal(contents, unknownBytes) {
		t.Fatalf("unknown entry changed: read=%v exact=%t", err, bytes.Equal(contents, unknownBytes))
	}
	objects, used := sourceInputMaterializerUsage(t, ctx, pool, backendKey)
	var reclaiming int
	var onlyMalformedRemains bool
	if err := pool.QueryRow(ctx, `SELECT count(*), COALESCE(bool_and(input_id=$2::uuid),FALSE)
		FROM carlina.source_input_reservations
		WHERE input_id IN ($1::uuid,$2::uuid) AND state='reclaiming'`,
		reservations[0].InputID, reservations[1].InputID).Scan(&reclaiming, &onlyMalformedRemains); err != nil {
		t.Fatal(err)
	}
	if objects != 1 || used != byteCount || reclaiming != 1 || !onlyMalformedRemains {
		t.Fatalf("fallback quota differs: objects=%d bytes=%d reclaiming=%d malformed_only=%t, want malformed input 1/%d/1", objects, used, reclaiming, onlyMalformedRemains, byteCount)
	}
	assertSourceInputMaterializerSentinel(t, ctx, store, managedKey, managedBytes)
	assertSourceInputMaterializerSentinel(t, ctx, store, previewKey, previewBytes)
	if err := os.Remove(unknown); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.source_input_reservations
		SET reclaim_expires_at=clock_timestamp()-interval '1 second'
		WHERE input_id IN ($1::uuid,$2::uuid) AND state='reclaiming'`,
		reservations[0].InputID, reservations[1].InputID); err != nil {
		t.Fatal(err)
	}
	if reclaimed, err := materializer.Reclaim(ctx); err != nil || reclaimed != 1 {
		t.Fatalf("retry malformed input reclaimed=%d error=%v, want 1 and nil", reclaimed, err)
	}
	if objects, used := sourceInputMaterializerUsage(t, ctx, pool, backendKey); objects != 0 || used != 0 {
		t.Fatalf("successfully synced batch remains charged: objects=%d bytes=%d", objects, used)
	}
	for _, reservation := range reservations {
		if _, err := store.Stat(ctx, reservation.ObjectKey); !errors.Is(err, storage.ErrObjectNotFound) {
			t.Fatalf("reclaimed batch input remains present: %v", err)
		}
	}
	assertSourceInputMaterializerSentinel(t, ctx, store, managedKey, managedBytes)
	assertSourceInputMaterializerSentinel(t, ctx, store, previewKey, previewBytes)
}

// A power cut can undo the last bookings but not the files, or the other way round.
func TestLeftoversOfInputsGoWhenAWorkerStartsPostgreSQL(t *testing.T) {
	ctx, pool := openSourceInputMaterializerDatabase(t)
	suffix := "leftovers-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	backendKey := "catalog.source-input-leftovers." + suffix
	insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, backendKey)
	store, err := storage.NewLocalStore(backendKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	queue, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewWithJobs(pool, queue)
	if err != nil {
		t.Fatal(err)
	}
	materializer, err := NewSourceInputMaterializer(repository, store)
	if err != nil {
		t.Fatal(err)
	}
	if err := materializer.RemoveLeftovers(ctx); err != nil {
		t.Fatalf("RemoveLeftovers() of an empty store = %v", err)
	}
	data := []byte("the bytes of an original")
	if err := testsupport.SaveImportLimits(ctx, pool, int64(len(data)), 2*int64(len(data))); err != nil {
		t.Fatal(err)
	}
	if err := repository.RegisterSourceInputBudget(ctx, backendKey); err != nil {
		t.Fatal(err)
	}
	producer, err := enqueueSourceInputMaterializerJob(t, ctx, pool, queue, suffix, "source.materialize", "leftovers")
	if err != nil {
		t.Fatal(err)
	}
	known, err := repository.ReserveSourceInput(ctx, producer.CurrentLease(), backendKey, int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	const finished, begun = "7d0f6a52-6a0c-4f0e-8f53-0d7a5c1b2e01", "7d0f6a52-6a0c-4f0e-8f53-0d7a5c1b2e02"
	for _, inputID := range []string{known.InputID, finished, begun} {
		stage, err := store.StageSourceInput(ctx, inputID, bytes.NewReader(data), int64(len(data)))
		if err != nil {
			t.Fatal(err)
		}
		if inputID == begun {
			continue
		}
		if _, err := store.CommitSourceInput(ctx, inputID, stage); err != nil {
			t.Fatal(err)
		}
	}
	if err := materializer.RemoveLeftovers(ctx); err != nil {
		t.Fatal(err)
	}
	if left, err := store.SourceInputs(); err != nil || len(left) != 1 || left[0] != known.InputID {
		t.Fatalf("left = %v, %v; want only the input with a reservation", left, err)
	}
	if _, err := store.Stat(ctx, known.ObjectKey); err != nil {
		t.Fatalf("the input with a reservation: %v", err)
	}
}
