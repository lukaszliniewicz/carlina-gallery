package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func newPairTestStore(t *testing.T) *LocalStore {
	t.Helper()
	store, err := NewLocalStore("tail-pair.private", filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	return store
}
func stagePairTestInputs(t *testing.T, store *LocalStore) ([2]StagedObject, [2]string) {
	t.Helper()
	stages := [2]StagedObject{stageBytes(t, store, []byte("tail catalogue bytes")), stageBytes(t, store, []byte("tail micro bytes"))}
	var keys [2]string
	for i := range stages {
		var err error
		keys[i], err = DerivativeObjectKey(testLibraryID, "jpeg", "jpg", stages[i].SHA256)
		if err != nil {
			t.Fatal(err)
		}
	}
	return stages, keys
}
func abortPairTestStages(t *testing.T, store *LocalStore, stages [2]StagedObject) {
	t.Helper()
	for _, stage := range stages {
		if err := store.Abort(context.Background(), stage); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(store.staging)
	if err != nil || len(entries) != 0 {
		t.Fatalf("staging residue after caller Abort: %d %v", len(entries), err)
	}
}
func assertPairTestObject(t *testing.T, store *LocalStore, key string, want []byte) {
	t.Helper()
	object, err := store.Open(context.Background(), key, 0, -1)
	if err != nil {
		t.Fatal(err)
	}
	actual, readErr := io.ReadAll(object.Reader)
	if err := errors.Join(readErr, object.Reader.Close()); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(actual, want) {
		t.Fatal("immutable object bytes differ")
	}
}
func assertPairStagesConsumed(t *testing.T, store *LocalStore, stages [2]StagedObject) {
	t.Helper()
	for _, stage := range stages {
		path, err := store.stagePath(stage)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stage name not consumed: %v", err)
		}
	}
}

func TestLocalStoreCommitPairFreshAndReplay(t *testing.T) {
	store := newPairTestStore(t)
	stages, keys := stagePairTestInputs(t, store)
	calls := []string{}
	syncReal := func(path string) error { calls = append(calls, path); return syncDirectory(path) }
	result, err := store.commitPair(context.Background(), stages, keys, syncReal)
	if err != nil {
		t.Fatal(err)
	}
	for i, info := range result {
		if !info.Created || info.Bytes != stages[i].Bytes || info.SHA256 != stages[i].SHA256 || info.Key != keys[i] {
			t.Fatal("fresh pair facts mismatch")
		}
	}
	if len(calls) != 3 || calls[2] != store.staging {
		t.Fatalf("fresh pair barriers: %v", calls)
	}
	assertPairStagesConsumed(t, store, stages)
	assertPairTestObject(t, store, keys[0], []byte("tail catalogue bytes"))
	assertPairTestObject(t, store, keys[1], []byte("tail micro bytes"))
	abortPairTestStages(t, store, stages)
	stages, replayKeys := stagePairTestInputs(t, store)
	calls = nil
	result, err = store.commitPair(context.Background(), stages, replayKeys, syncReal)
	if err != nil {
		t.Fatal(err)
	}
	if result[0].Created || result[1].Created || len(calls) != 1 || calls[0] != store.staging {
		t.Fatal("idempotent pair facts/barriers mismatch")
	}
	assertPairStagesConsumed(t, store, stages)
	abortPairTestStages(t, store, stages)
}
func TestLocalStoreCommitPairDuplicateKeyAndSameParentBarriers(t *testing.T) {
	t.Run("identical duplicate key", func(t *testing.T) {
		store := newPairTestStore(t)
		stages := [2]StagedObject{stageBytes(t, store, []byte("identical tiny encoding")), stageBytes(t, store, []byte("identical tiny encoding"))}
		key, err := DerivativeObjectKey(testLibraryID, "jpeg", "jpg", stages[0].SHA256)
		if err != nil {
			t.Fatal(err)
		}
		result, err := store.CommitPair(context.Background(), stages, [2]string{key, key})
		if err != nil || !result[0].Created || result[1].Created {
			t.Fatalf("duplicate key: %+v %v", result, err)
		}
		assertPairTestObject(t, store, key, []byte("identical tiny encoding"))
		assertPairStagesConsumed(t, store, stages)
		abortPairTestStages(t, store, stages)
	})
	t.Run("each new destination retains barrier", func(t *testing.T) {
		store := newPairTestStore(t)
		stages, _ := stagePairTestInputs(t, store)
		keys := [2]string{"same-parent/one", "same-parent/two"}
		var calls []string
		_, err := store.commitPair(context.Background(), stages, keys, func(path string) error { calls = append(calls, path); return syncDirectory(path) })
		if err != nil {
			t.Fatal(err)
		}
		if len(calls) != 3 || calls[0] != calls[1] || calls[2] != store.staging {
			t.Fatal("same-parent destinations lost a barrier")
		}
		abortPairTestStages(t, store, stages)
	})
}
func TestLocalStoreCommitPairConflictRetainsPriorLinksAndNeverOverwrites(t *testing.T) {
	store := newPairTestStore(t)
	existing := stageBytes(t, store, []byte("retained original destination"))
	existingKey := "conflicts/existing"
	if _, err := store.Commit(context.Background(), existing, existingKey); err != nil {
		t.Fatal(err)
	}
	if err := store.Abort(context.Background(), existing); err != nil {
		t.Fatal(err)
	}
	stages, keys := stagePairTestInputs(t, store)
	keys[1] = existingKey
	result, err := store.CommitPair(context.Background(), stages, keys)
	if !errors.Is(err, ErrObjectConflict) || result != ([2]ObjectInfo{}) {
		t.Fatalf("conflict returned success: %+v %v", result, err)
	}
	assertPairTestObject(t, store, existingKey, []byte("retained original destination"))
	assertPairTestObject(t, store, keys[0], []byte("tail catalogue bytes"))
	abortPairTestStages(t, store, stages)
}
func TestLocalStoreCommitPairConcurrentMatchingPairs(t *testing.T) {
	store := newPairTestStore(t)
	first, keys := stagePairTestInputs(t, store)
	second, otherKeys := stagePairTestInputs(t, store)
	if keys != otherKeys {
		t.Fatal("matching fixture keys differ")
	}
	begin := make(chan struct{})
	var wait sync.WaitGroup
	var results [2][2]ObjectInfo
	var failures [2]error
	for i, stages := range [2][2]StagedObject{first, second} {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-begin
			results[i], failures[i] = store.CommitPair(context.Background(), stages, keys)
		}()
	}
	close(begin)
	wait.Wait()
	for i := range results {
		if failures[i] != nil {
			t.Fatal(failures[i])
		}
		for n, info := range results[i] {
			if info.Bytes != first[n].Bytes || info.SHA256 != first[n].SHA256 {
				t.Fatal("concurrent facts differ")
			}
		}
	}
	for n := range 2 {
		created := 0
		for i := range 2 {
			if results[i][n].Created {
				created++
			}
		}
		if created != 1 {
			t.Fatal("concurrent immutable publication not created exactly once")
		}
	}
	assertPairStagesConsumed(t, store, first)
	assertPairStagesConsumed(t, store, second)
	assertPairTestObject(t, store, keys[0], []byte("tail catalogue bytes"))
	assertPairTestObject(t, store, keys[1], []byte("tail micro bytes"))
	abortPairTestStages(t, store, first)
	abortPairTestStages(t, store, second)
}
func TestLocalStoreCommitPairRejectsForeignInvalidDuplicateAndCancelled(t *testing.T) {
	for _, kind := range []string{"foreign", "invalid-key", "duplicate-handle", "cancelled", "invalid-size", "invalid-sha", "read-only"} {
		t.Run(kind, func(t *testing.T) {
			store := newPairTestStore(t)
			stages, keys := stagePairTestInputs(t, store)
			original := stages
			ctx := context.Background()
			target := store
			switch kind {
			case "foreign":
				foreign := newPairTestStore(t)
				other := stageBytes(t, foreign, []byte("foreign"))
				t.Cleanup(func() {
					if err := foreign.Abort(context.Background(), other); err != nil {
						t.Error(err)
					}
				})
				stages[1] = other
			case "invalid-key":
				keys[1] = "../escape"
			case "duplicate-handle":
				stages[1] = stages[0]
			case "cancelled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			case "invalid-size":
				stages[1].Bytes++
			case "invalid-sha":
				stages[1].SHA256 = "bad"
			case "read-only":
				copyStore := *store
				copyStore.readOnly = true
				target = &copyStore
			}
			result, err := target.CommitPair(ctx, stages, keys)
			if err == nil || result != ([2]ObjectInfo{}) {
				t.Fatal("invalid pair returned success")
			}
			abortPairTestStages(t, store, original)
		})
	}
}
func TestLocalStoreCommitPairPreviewSurvivesDestinationAndFinalSyncFailure(t *testing.T) {
	for _, failure := range []string{"destination", "final-staging", "cancel-between-barriers"} {
		t.Run(failure, func(t *testing.T) {
			store := newPairTestStore(t)
			preview := []byte("first useful dense preview")
			first := stageBytes(t, store, preview)
			firstKey, err := DerivativeObjectKey(testLibraryID, "jpeg", "jpg", first.SHA256)
			if err != nil {
				t.Fatal(err)
			}
			info, err := store.Commit(context.Background(), first, firstKey)
			if err != nil || !info.Created {
				t.Fatal("first preview commit failed")
			}
			if err := store.Abort(context.Background(), first); err != nil {
				t.Fatal(err)
			}
			// This read deliberately precedes both tail Stage calls.
			assertPairTestObject(t, store, firstKey, preview)
			stages, keys := stagePairTestInputs(t, store)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			injected := errors.New("private injected barrier failure")
			failedFinal := false
			syncFault := func(path string) error {
				if failure == "destination" && path != store.staging {
					return injected
				}
				if failure == "final-staging" && path == store.staging {
					assertPairStagesConsumed(t, store, stages)
					failedFinal = true
					return injected
				}
				err := syncDirectory(path)
				if failure == "cancel-between-barriers" {
					cancel()
				}
				return err
			}
			result, err := store.commitPair(ctx, stages, keys, syncFault)
			if err == nil || result != ([2]ObjectInfo{}) {
				t.Fatal("failed pair returned success")
			}
			if failure == "final-staging" && !failedFinal {
				t.Fatal("final barrier fault not reached")
			}
			if failure == "cancel-between-barriers" && !errors.Is(err, context.Canceled) {
				t.Fatal("inter-phase cancellation not observed")
			}
			abortPairTestStages(t, store, stages)
			assertPairTestObject(t, store, firstKey, preview)
			assertPairTestObject(t, store, keys[0], []byte("tail catalogue bytes"))
			assertPairTestObject(t, store, keys[1], []byte("tail micro bytes"))
		})
	}
}

func TestLocalStoreCommitPairCancellationAfterLinks(t *testing.T) {
	store := newPairTestStore(t)
	stages, keys := stagePairTestInputs(t, store)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reachedBarrier := false
	result, err := store.commitPair(ctx, stages, keys, func(string) error {
		// The existing barrier callback is reached only after both link attempts.
		for _, key := range keys {
			_, path, pathErr := store.objectPath(key)
			if pathErr != nil {
				t.Fatal(pathErr)
			}
			info, statErr := os.Lstat(path)
			if statErr != nil || !info.Mode().IsRegular() {
				t.Fatal("both immutable links must exist before the first barrier")
			}
		}
		reachedBarrier = true
		cancel()
		return ctx.Err()
	})
	if !reachedBarrier || !errors.Is(err, context.Canceled) || result != ([2]ObjectInfo{}) {
		t.Fatalf("post-link cancellation returned success: %+v %v", result, err)
	}
	for _, stage := range stages {
		path, pathErr := store.stagePath(stage)
		if pathErr != nil {
			t.Fatal(pathErr)
		}
		if _, statErr := os.Lstat(path); statErr != nil {
			t.Fatal("post-link failure must leave stage cleanup to the caller")
		}
	}
	abortPairTestStages(t, store, stages)
	assertPairTestObject(t, store, keys[0], []byte("tail catalogue bytes"))
	assertPairTestObject(t, store, keys[1], []byte("tail micro bytes"))
}
