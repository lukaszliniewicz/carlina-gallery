package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestDeleteSourceInputsRemovesSixteenAndNothingElse(t *testing.T) {
	ctx := context.Background()
	store := sourceInputBatchStore(t)
	ids := make([]string, 16)
	for index := range ids {
		ids[index] = sourceInputBatchID(index)
		writeSourceInputBatchObject(t, store, ids[index])
		if _, err := store.StageSourceInput(ctx, ids[index], strings.NewReader("pending-stage"), 13); err != nil {
			t.Fatal(err)
		}
	}
	otherID := sourceInputBatchID(99)
	otherKey, _ := writeSourceInputBatchObject(t, store, otherID)
	otherStage, err := store.StageSourceInput(ctx, otherID, strings.NewReader("other-stage"), 11)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"originals/sentinel", "previews/sentinel"} {
		stage, err := store.Stage(ctx, strings.NewReader("preserve"), 8)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Commit(ctx, stage, key); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.DeleteSourceInputs(ctx, ids); err != nil {
		t.Fatal(err)
	}
	for _, inputID := range ids {
		key, _ := SourceInputObjectKey(inputID)
		_, objectPath, _ := store.objectPath(key)
		token, _ := sourceInputStageToken(inputID)
		for _, gone := range []string{filepath.Dir(objectPath), filepath.Join(store.staging, token)} {
			if _, err := os.Lstat(gone); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s is still there: %v", filepath.Base(gone), err)
			}
		}
	}
	if left, err := store.SourceInputs(); err != nil || !reflect.DeepEqual(left, []string{otherID}) {
		t.Fatalf("SourceInputs() = %v, %v; want only the other one", left, err)
	}
	for _, key := range []string{"originals/sentinel", "previews/sentinel"} {
		assertSourceInputBatchBytes(t, store, key, "preserve")
	}
	assertSourceInputBatchBytes(t, store, otherKey, "input-bytes")
	stagePath, err := store.stagePath(otherStage)
	if err != nil {
		t.Fatal(err)
	}
	if content, err := os.ReadFile(stagePath); err != nil || string(content) != "other-stage" {
		t.Fatalf("other reservation stage changed: bytes=%q error=%v", content, err)
	}
}

func TestDeleteSourceInputsPrevalidatesEntireBatchBeforeMutation(t *testing.T) {
	store := sourceInputBatchStore(t)
	key, _ := writeSourceInputBatchObject(t, store, testInputID)
	stage, err := store.StageSourceInput(context.Background(), testInputID, strings.NewReader("pending"), 7)
	if err != nil {
		t.Fatal(err)
	}
	seventeen := []string{testInputID}
	for index := range 16 {
		seventeen = append(seventeen, sourceInputBatchID(index))
	}
	for name, ids := range map[string][]string{
		"nil": nil, "empty": {}, "seventeen": seventeen,
		"duplicate": {testInputID, testInputID}, "uppercase": {testInputID, strings.ToUpper(testInputID)},
		"path": {testInputID, "../originals"}, "whitespace": {testInputID, " " + testInputID},
	} {
		t.Run(name, func(t *testing.T) {
			if err := store.DeleteSourceInputs(context.Background(), ids); err == nil {
				t.Fatal("invalid batch was accepted")
			}
			assertSourceInputBatchBytes(t, store, key, "input-bytes")
			stagePath, err := store.stagePath(stage)
			if err != nil {
				t.Fatal(err)
			}
			if content, err := os.ReadFile(stagePath); err != nil || string(content) != "pending" {
				t.Fatalf("invalid trailing ID allowed stage mutation: bytes=%q error=%v", content, err)
			}
		})
	}
}

func TestDeleteSourceInputsUnknownContentsLeavePartialRemovalRetryable(t *testing.T) {
	store := sourceInputBatchStore(t)
	ids := []string{sourceInputBatchID(0), sourceInputBatchID(1)}
	firstKey, firstPath := writeSourceInputBatchObject(t, store, ids[0])
	_, secondPath := writeSourceInputBatchObject(t, store, ids[1])
	unknown := filepath.Join(filepath.Dir(secondPath), "owned-test-unknown")
	if err := os.WriteFile(unknown, []byte("preserve unknown contents"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteSourceInputs(context.Background(), ids); err == nil {
		t.Fatal("batch accepted unknown directory contents")
	}
	if _, err := store.Stat(context.Background(), firstKey); !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("first reservation was not removed before the second failed: %v", err)
	}
	if content, err := os.ReadFile(unknown); err != nil || string(content) != "preserve unknown contents" {
		t.Fatalf("unknown content changed: bytes=%q error=%v", content, err)
	}
	if err := os.Remove(unknown); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteSourceInputs(context.Background(), ids); err != nil {
		t.Fatalf("retry after removing only the owned unknown fixture: %v", err)
	}
	for _, path := range []string{firstPath, secondPath} {
		if _, err := os.Lstat(filepath.Dir(path)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("reservation directory survived retry: %v", err)
		}
	}
}

func TestDeleteSourceInputsMixedSymlinksRejectAndRetryWithoutFollowing(t *testing.T) {
	for _, location := range []string{"stage", "object", "parent"} {
		t.Run(location, func(t *testing.T) {
			store := sourceInputBatchStore(t)
			ids := []string{sourceInputBatchID(0), sourceInputBatchID(1)}
			firstKey, _ := writeSourceInputBatchObject(t, store, ids[0])
			_, path := writeSourceInputBatchObject(t, store, ids[1])
			outside := t.TempDir()
			original := filepath.Join(outside, "original")
			if err := os.WriteFile(original, []byte("unrelated original"), 0o600); err != nil {
				t.Fatal(err)
			}
			link, target := path, original
			if location == "stage" {
				token, _ := sourceInputStageToken(ids[1])
				link = filepath.Join(store.staging, token)
			} else {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if location == "parent" {
					link, target = filepath.Dir(path), outside
					if err := os.Remove(link); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := os.Symlink(target, link); err != nil {
				t.Skipf("symlink fixture unavailable: %v", err)
			}
			if err := store.DeleteSourceInputs(context.Background(), ids); err == nil {
				t.Fatal("batch accepted a reservation symlink")
			}
			if _, err := store.Stat(context.Background(), firstKey); !errors.Is(err, ErrObjectNotFound) {
				t.Fatalf("first reservation was not removed before symlink rejection: %v", err)
			}
			if err := os.Remove(link); err != nil {
				t.Fatal(err)
			}
			if err := store.DeleteSourceInputs(context.Background(), ids); err != nil {
				t.Fatalf("retry after owned symlink removal: %v", err)
			}
			if content, err := os.ReadFile(original); err != nil || string(content) != "unrelated original" {
				t.Fatalf("symlink cleanup affected unrelated bytes: %q, %v", content, err)
			}
		})
	}
}

func TestDeleteSourceInputsReadOnlyAndCancellationReturnErrors(t *testing.T) {
	store := sourceInputBatchStore(t)
	id := sourceInputBatchID(0)
	key, _ := writeSourceInputBatchObject(t, store, id)
	readOnly, err := NewReadOnlyLocalStore(store.BackendKey(), store.root)
	if err != nil {
		t.Fatal(err)
	}
	if err := readOnly.DeleteSourceInputs(context.Background(), []string{id}); !errors.Is(err, ErrReadOnlyStore) {
		t.Fatalf("read-only batch=%v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := store.DeleteSourceInputs(ctx, []string{id}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled batch=%v", err)
	}
	assertSourceInputBatchBytes(t, store, key, "input-bytes")
	if err := store.DeleteSourceInputs(context.Background(), []string{id}); err != nil {
		t.Fatalf("retry of the cancelled batch=%v", err)
	}
}

func TestDeleteSourceInputsMissingNamespaceAndNamespaceSymlink(t *testing.T) {
	store := sourceInputBatchStore(t)
	ids := []string{sourceInputBatchID(0)}
	if err := store.DeleteSourceInputs(context.Background(), ids); err != nil {
		t.Fatalf("nothing to delete: %v", err)
	}
	outside := t.TempDir()
	original := filepath.Join(outside, "original")
	if err := os.WriteFile(original, []byte("preserve outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(store.root, "inputs")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink fixture unavailable: %v", err)
	}
	if err := store.DeleteSourceInputs(context.Background(), ids); err == nil {
		t.Fatal("batch accepted a symlinked input namespace")
	}
	if content, err := os.ReadFile(original); err != nil || string(content) != "preserve outside" {
		t.Fatalf("namespace cleanup affected unrelated bytes=%q error=%v", content, err)
	}
}

// A power cut can leave files of which the database knows nothing any more.
func TestSourceInputsFindsEveryFileOfAnInput(t *testing.T) {
	store := sourceInputBatchStore(t)
	if found, err := store.SourceInputs(); err != nil || len(found) != 0 {
		t.Fatalf("SourceInputs() of a new store = %v, %v", found, err)
	}
	finished, begun := sourceInputBatchID(1), sourceInputBatchID(2)
	writeSourceInputBatchObject(t, store, finished)
	if _, err := store.StageSourceInput(context.Background(), begun, strings.NewReader("half"), 4); err != nil {
		t.Fatal(err)
	}
	stageBytes(t, store, []byte("an upload")) // Something else that is being written.
	if err := os.Mkdir(filepath.Join(store.root, "inputs", "not-ours"), 0o700); err != nil {
		t.Fatal(err)
	}
	found, err := store.SourceInputs()
	slices.Sort(found)
	if err != nil || !slices.Equal(found, []string{finished, begun}) {
		t.Fatalf("SourceInputs() = %v, %v; want %v", found, err, []string{finished, begun})
	}
}

func sourceInputBatchID(index int) string {
	return fmt.Sprintf("00000000-0000-4000-8000-%012x", index+1)
}

func sourceInputBatchStore(t *testing.T) *LocalStore {
	t.Helper()
	store, err := NewLocalStore("source-input-batch", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func writeSourceInputBatchObject(t *testing.T, store *LocalStore, inputID string) (string, string) {
	t.Helper()
	stage, err := store.StageSourceInput(context.Background(), inputID, strings.NewReader("input-bytes"), 11)
	if err != nil {
		t.Fatal(err)
	}
	object, err := store.CommitSourceInput(context.Background(), inputID, stage)
	if err != nil {
		t.Fatal(err)
	}
	_, path, err := store.objectPath(object.Key)
	if err != nil {
		t.Fatal(err)
	}
	return object.Key, path
}

func assertSourceInputBatchBytes(t *testing.T, store *LocalStore, key, expected string) {
	t.Helper()
	object, err := store.Open(context.Background(), key, 0, -1)
	if err != nil {
		t.Fatal(err)
	}
	content, readErr := io.ReadAll(object.Reader)
	closeErr := object.Reader.Close()
	if readErr != nil || closeErr != nil || string(content) != expected {
		t.Fatalf("preserved object bytes=%q read=%v close=%v, want %q", content, readErr, closeErr, expected)
	}
}
