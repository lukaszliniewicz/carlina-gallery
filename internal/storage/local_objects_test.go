package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

const testLibraryID = "019c1234-5678-7abc-8def-0123456789ab"

func TestLocalStoreStageCommitReadAndDelete(t *testing.T) {
	t.Parallel()

	store, err := NewLocalStore("originals.test", filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatalf("NewLocalStore() error = %v", err)
	}
	contents := []byte("Carlina immutable original bytes")
	wantHash := sha256.Sum256(contents)
	staged, err := store.Stage(context.Background(), bytes.NewReader(contents), 1024)
	if err != nil {
		t.Fatalf("Stage() error = %v", err)
	}
	if staged.Bytes != int64(len(contents)) || staged.SHA256 != hex.EncodeToString(wantHash[:]) {
		t.Fatalf("staged = %+v", staged)
	}
	prefix, err := store.ReadStagedPrefix(context.Background(), staged, 7)
	if err != nil || string(prefix) != "Carlina" {
		t.Fatalf("ReadStagedPrefix() = %q, %v", prefix, err)
	}
	key, err := OriginalObjectKey(testLibraryID, staged.SHA256)
	if err != nil {
		t.Fatalf("OriginalObjectKey() error = %v", err)
	}
	committed, err := store.Commit(context.Background(), staged, key)
	if err != nil {
		t.Fatalf("Commit() error = %v", err)
	}
	if !committed.Created || committed.Key != key || committed.Bytes != int64(len(contents)) || committed.SHA256 != staged.SHA256 {
		t.Fatalf("committed = %+v", committed)
	}

	stat, err := store.Stat(context.Background(), key)
	if err != nil || stat.Key != key || stat.Bytes != int64(len(contents)) {
		t.Fatalf("Stat() = %+v, %v", stat, err)
	}
	rangeResult, err := store.Open(context.Background(), key, 8, 9)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	rangeBytes, readErr := io.ReadAll(rangeResult.Reader)
	closeErr := rangeResult.Reader.Close()
	if readErr != nil || closeErr != nil || string(rangeBytes) != "immutable" || rangeResult.Offset != 8 || rangeResult.Length != 9 {
		t.Fatalf("range = %q, %+v, read=%v close=%v", rangeBytes, rangeResult, readErr, closeErr)
	}

	if err := store.Delete(context.Background(), key); err != nil {
		t.Fatalf("Delete() error = %v", err)
	}
	if _, err := store.Stat(context.Background(), key); !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("Stat(deleted) error = %v", err)
	}
}

func TestLocalStoreCommitIsIdempotentAndNeverOverwrites(t *testing.T) {
	t.Parallel()

	store, err := NewLocalStore("originals.test", filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	first := stageBytes(t, store, []byte("same bytes"))
	key, _ := OriginalObjectKey(testLibraryID, first.SHA256)
	if _, err := store.Commit(context.Background(), first, key); err != nil {
		t.Fatal(err)
	}
	second := stageBytes(t, store, []byte("same bytes"))
	replay, err := store.Commit(context.Background(), second, key)
	if err != nil || replay.Created {
		t.Fatalf("idempotent Commit() = %+v, %v", replay, err)
	}

	conflicting := stageBytes(t, store, []byte("different bytes"))
	if _, err := store.Commit(context.Background(), conflicting, key); !errors.Is(err, ErrObjectConflict) {
		t.Fatalf("conflicting Commit() error = %v", err)
	}
	if err := store.Abort(context.Background(), conflicting); err != nil {
		t.Fatalf("Abort(conflict) error = %v", err)
	}
	result, err := store.Open(context.Background(), key, 0, -1)
	if err != nil {
		t.Fatal(err)
	}
	actual, _ := io.ReadAll(result.Reader)
	_ = result.Reader.Close()
	if string(actual) != "same bytes" {
		t.Fatalf("committed bytes = %q", actual)
	}
}

func TestLocalStoreCreatesNewObjectsAndSyncsThemTogether(t *testing.T) {
	t.Parallel()
	store, err := NewLocalStore("previews.test", filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	keys := []string{"previews/ab/one.jxl", "previews/ab/two.jxl", "previews/cd/three.jxl"}
	for _, key := range keys {
		created, err := store.Create(t.Context(), key, strings.NewReader(key), 100)
		sum := sha256.Sum256([]byte(key))
		if err != nil || created.Key != key || created.Bytes != int64(len(key)) || created.SHA256 != hex.EncodeToString(sum[:]) {
			t.Fatalf("Create(%s) = %+v, %v", key, created, err)
		}
	}
	if err := store.Sync(t.Context(), keys...); err != nil {
		t.Fatalf("Sync() = %v", err)
	}
	if err := store.Sync(t.Context(), keys[0], "previews/ab/never-written.jxl"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Sync() of a file that is not there = %v", err)
	}
	if _, err := store.Create(t.Context(), keys[0], strings.NewReader("other"), 100); !errors.Is(err, ErrObjectConflict) {
		t.Fatalf("Create() of a key that exists = %v, want a conflict", err)
	}
	// Neither what is too large nor what breaks off leaves a file.
	if _, err := store.Create(t.Context(), "previews/ef/large.jxl", strings.NewReader("four"), 3); !errors.Is(err, ErrObjectTooLarge) {
		t.Fatalf("Create() above the limit = %v", err)
	}
	broken := errors.New("broken")
	if _, err := store.Create(t.Context(), "previews/ef/broken.jxl", io.MultiReader(strings.NewReader("half"), iotest.ErrReader(broken)), 100); !errors.Is(err, broken) {
		t.Fatalf("Create() of something that breaks off = %v", err)
	}
	if left, err := os.ReadDir(filepath.Join(store.root, "previews", "ef")); err != nil || len(left) != 0 {
		t.Fatalf("files left behind: %v, %v", left, err)
	}
	if opened, err := store.Open(t.Context(), keys[0], 0, -1); err != nil {
		t.Fatal(err)
	} else if contents, _ := io.ReadAll(opened.Reader); string(contents) != keys[0] {
		t.Fatalf("contents = %q, want those of the first Create", contents)
	} else {
		_ = opened.Reader.Close()
	}
	readOnly, err := NewReadOnlyLocalStore(store.BackendKey(), store.root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readOnly.Create(t.Context(), "previews/ab/four.jxl", strings.NewReader("x"), 1); !errors.Is(err, ErrReadOnlyStore) {
		t.Fatalf("Create() in a read-only store = %v", err)
	}
}

func TestLocalStoreBoundsAndCleansStages(t *testing.T) {
	t.Parallel()

	store, err := NewLocalStore("originals.test", filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Stage(context.Background(), strings.NewReader("too large"), 3); !errors.Is(err, ErrObjectTooLarge) {
		t.Fatalf("Stage(too large) error = %v", err)
	}
	entries, err := os.ReadDir(store.staging)
	if err != nil || len(entries) != 0 {
		t.Fatalf("staging after rejected stream = %v, %v", entries, err)
	}

	first := stageBytes(t, store, []byte("one"))
	second := stageBytes(t, store, []byte("two"))
	old := time.Now().Add(-2 * time.Hour)
	for _, token := range []string{first.token, second.token} {
		if err := os.Chtimes(filepath.Join(store.staging, token), old, old); err != nil {
			t.Fatalf("age stage: %v", err)
		}
	}
	removed, err := store.CleanupStaging(context.Background(), time.Now().Add(-time.Hour), 1)
	if err != nil || removed != 1 {
		t.Fatalf("first CleanupStaging() = %d, %v", removed, err)
	}
	removed, err = store.CleanupStaging(context.Background(), time.Now().Add(-time.Hour), 10)
	if err != nil || removed != 1 {
		t.Fatalf("second CleanupStaging() = %d, %v", removed, err)
	}
}

func TestLocalStoreRejectsInvalidKeysRangesAndForeignStages(t *testing.T) {
	t.Parallel()

	store, err := NewLocalStore("originals.test", filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	staged := stageBytes(t, store, []byte("fixture"))
	for _, key := range []string{"", "../escape", "/absolute", "a//b", ".staging/object", `a\\b`} {
		if _, err := store.Commit(context.Background(), staged, key); err == nil {
			t.Errorf("Commit(%q) error = nil", key)
		}
	}
	foreign := staged
	foreign.storeKey = "other.store"
	if _, err := store.Commit(context.Background(), foreign, "safe/object"); err == nil {
		t.Fatal("Commit(foreign stage) error = nil")
	}
	if err := store.Abort(context.Background(), staged); err != nil {
		t.Fatal(err)
	}
	if _, err := OriginalObjectKey("not-a-uuid", strings.Repeat("a", 64)); err == nil {
		t.Fatal("OriginalObjectKey(invalid library) error = nil")
	}
	cacheKey, err := CacheObjectKey(testLibraryID, strings.Repeat("a", 64))
	if err != nil || cacheKey != "libraries/"+testLibraryID+"/cache/sha256/aa/aa/"+strings.Repeat("a", 64) {
		t.Fatalf("CacheObjectKey() = %q, %v", cacheKey, err)
	}
}

func TestLocalStoreHonorsCancelledContext(t *testing.T) {
	t.Parallel()

	store, err := NewLocalStore("originals.test", filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := store.Stage(ctx, strings.NewReader("fixture"), 100); !errors.Is(err, context.Canceled) {
		t.Fatalf("Stage(cancelled) error = %v", err)
	}
	if err := store.Probe(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Probe(cancelled) error = %v", err)
	}
}

func TestNewReadOnlyLocalStoreUsesExistingRootWithoutWrites(t *testing.T) {
	t.Parallel()

	root := filepath.Join(t.TempDir(), "objects")
	staging := filepath.Join(root, stagingDirectoryName)
	if err := os.MkdirAll(staging, 0o750); err != nil {
		t.Fatal(err)
	}
	objectPath := filepath.Join(root, "safe", "object")
	if err := os.MkdirAll(filepath.Dir(objectPath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(objectPath, []byte("read-only bytes"), 0o640); err != nil {
		t.Fatal(err)
	}

	// A historical timestamp makes a write probe observable even if it creates
	// and removes its temporary file before construction returns.
	historical := time.Date(2001, time.February, 3, 4, 5, 6, 0, time.UTC)
	for _, directory := range []string{root, staging} {
		if err := os.Chtimes(directory, historical, historical); err != nil {
			t.Fatal(err)
		}
	}
	rootBefore, err := os.Stat(root)
	if err != nil {
		t.Fatal(err)
	}
	stagingBefore, err := os.Stat(staging)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o550); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(staging, 0o550); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(staging, 0o750)
		_ = os.Chmod(root, 0o750)
	})

	store, err := NewReadOnlyLocalStore("previews.test", root)
	if err != nil {
		t.Fatalf("NewReadOnlyLocalStore() error = %v", err)
	}
	rootAfter, err := os.Stat(root)
	if err != nil {
		t.Fatal(err)
	}
	stagingAfter, err := os.Stat(staging)
	if err != nil {
		t.Fatal(err)
	}
	if !rootAfter.ModTime().Equal(rootBefore.ModTime()) || !stagingAfter.ModTime().Equal(stagingBefore.ModTime()) {
		t.Fatalf("read-only construction changed directory timestamps: root %s -> %s, staging %s -> %s",
			rootBefore.ModTime(), rootAfter.ModTime(), stagingBefore.ModTime(), stagingAfter.ModTime())
	}
	for _, directory := range []string{root, staging} {
		entries, err := os.ReadDir(directory)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".carlina-write-probe-") {
				t.Fatalf("read-only construction left a write probe in %q", directory)
			}
		}
	}

	info, err := store.Stat(context.Background(), "safe/object")
	if err != nil || info.Bytes != int64(len("read-only bytes")) {
		t.Fatalf("Stat() = %+v, %v", info, err)
	}
	opened, err := store.Open(context.Background(), "safe/object", 0, -1)
	if err != nil {
		t.Fatal(err)
	}
	contents, readErr := io.ReadAll(opened.Reader)
	closeErr := opened.Reader.Close()
	if readErr != nil || closeErr != nil || string(contents) != "read-only bytes" {
		t.Fatalf("Open() = %q, read=%v close=%v", contents, readErr, closeErr)
	}

	staged := StagedObject{storeKey: "previews.test", token: "stage-example", Bytes: 1, SHA256: strings.Repeat("a", 64)}
	mutations := map[string]error{
		"stage": func() error {
			_, err := store.Stage(context.Background(), strings.NewReader("x"), 1)
			return err
		}(),
		"commit": func() error {
			_, err := store.Commit(context.Background(), staged, "safe/new-object")
			return err
		}(),
		"abort":   store.Abort(context.Background(), staged),
		"delete":  store.Delete(context.Background(), "safe/object"),
		"cleanup": func() error { _, err := store.CleanupStaging(context.Background(), time.Now(), 1); return err }(),
		"probe":   store.Probe(context.Background()),
	}
	for operation, err := range mutations {
		if !errors.Is(err, ErrReadOnlyStore) {
			t.Errorf("%s error = %v, want ErrReadOnlyStore", operation, err)
		}
	}
	contents, err = os.ReadFile(objectPath)
	if err != nil || string(contents) != "read-only bytes" {
		t.Fatalf("read-only mutation changed object: %q, %v", contents, err)
	}
}

func TestNewReadOnlyLocalStoreRejectsMissingStagingWithoutCreatingIt(t *testing.T) {
	t.Parallel()

	root := filepath.Join(t.TempDir(), "objects")
	if err := os.Mkdir(root, 0o750); err != nil {
		t.Fatal(err)
	}
	if _, err := NewReadOnlyLocalStore("previews.test", root); err == nil {
		t.Fatal("NewReadOnlyLocalStore() error = nil")
	}
	if _, err := os.Lstat(filepath.Join(root, stagingDirectoryName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read-only construction created staging directory: %v", err)
	}
}

func TestLocalStoreRejectsSymlinkedObjectDirectory(t *testing.T) {
	t.Parallel()

	store, err := NewLocalStore("originals.test", filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(store.root, "libraries")); err != nil {
		t.Skipf("symbolic links are unavailable: %v", err)
	}
	staged := stageBytes(t, store, []byte("must stay inside the store"))
	key, _ := OriginalObjectKey(testLibraryID, staged.SHA256)
	if _, err := store.Commit(context.Background(), staged, key); err == nil {
		t.Fatal("Commit() through symlink error = nil")
	}
	entries, err := os.ReadDir(outside)
	if err != nil || len(entries) != 0 {
		t.Fatalf("outside directory was modified: entries=%v error=%v", entries, err)
	}
	if err := store.Abort(context.Background(), staged); err != nil {
		t.Fatal(err)
	}
	outsideObject := filepath.Join(outside, "escape")
	if err := os.WriteFile(outsideObject, []byte("must remain"), 0o600); err != nil {
		t.Fatal(err)
	}
	for operation, err := range map[string]error{
		"stat":   statError(store, "libraries/escape"),
		"open":   openError(store, "libraries/escape"),
		"delete": store.Delete(context.Background(), "libraries/escape"),
	} {
		if err == nil {
			t.Errorf("%s through symlink error = nil", operation)
		}
	}
	contents, err := os.ReadFile(outsideObject)
	if err != nil || string(contents) != "must remain" {
		t.Fatalf("outside object changed: contents=%q error=%v", contents, err)
	}
}

func statError(store *LocalStore, key string) error {
	_, err := store.Stat(context.Background(), key)
	return err
}

func openError(store *LocalStore, key string) error {
	_, err := store.Open(context.Background(), key, 0, -1)
	return err
}

func stageBytes(t *testing.T, store *LocalStore, contents []byte) StagedObject {
	t.Helper()
	staged, err := store.Stage(context.Background(), bytes.NewReader(contents), 1024)
	if err != nil {
		t.Fatalf("Stage() error = %v", err)
	}
	return staged
}
