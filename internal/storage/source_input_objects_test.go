package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testInputID = "abcdefab-abcd-4abc-8abc-abcdefabcdef"

func TestSourceInputStagingAndCleanupPreserveOtherObjects(t *testing.T) {
	ctx := context.Background()
	store, err := NewLocalStore("source-input-test", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("exact source bytes")
	for _, namespace := range []string{"originals", "cache"} {
		staged, err := store.Stage(ctx, bytes.NewReader(data), int64(len(data)))
		if err != nil {
			t.Fatal(err)
		}
		key, err := contentAddressedObjectKey(testLibraryID, namespace, staged.SHA256)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Commit(ctx, staged, key); err != nil {
			t.Fatal(err)
		}
	}
	staged, err := store.StageSourceInput(ctx, testInputID, bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StageSourceInput(ctx, testInputID, strings.NewReader("replacement"), 100); !errors.Is(err, ErrObjectConflict) {
		t.Fatalf("duplicate stage = %v, want conflict", err)
	}
	if removed, err := store.CleanupStaging(ctx, time.Now().Add(time.Hour), 10); err != nil || removed != 0 {
		t.Fatalf("age cleanup removed a reservation stage: %d, %v", removed, err)
	}
	otherID := "11111111-1111-4111-8111-111111111111"
	if _, err := store.CommitSourceInput(ctx, otherID, staged); !errors.Is(err, ErrObjectConflict) {
		t.Fatalf("cross-reservation commit = %v, want conflict", err)
	}
	object, err := store.CommitSourceInput(ctx, testInputID, staged)
	if err != nil {
		t.Fatal(err)
	}
	read, err := store.Open(ctx, object.Key, 0, -1)
	if err != nil {
		t.Fatal(err)
	}
	actual, err := io.ReadAll(read.Reader)
	closeErr := read.Reader.Close()
	if err != nil || closeErr != nil || !bytes.Equal(data, actual) {
		t.Fatalf("input readback differs: %v, %v", err, closeErr)
	}
	for range 2 {
		if err := store.DeleteSourceInput(ctx, testInputID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.Stat(ctx, object.Key); !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("deleted input still present: %v", err)
	}
	for _, namespace := range []string{"originals", "cache"} {
		key, _ := contentAddressedObjectKey(testLibraryID, namespace, staged.SHA256)
		if _, err := store.Stat(ctx, key); err != nil {
			t.Fatalf("cleanup affected %s object: %v", namespace, err)
		}
	}
}

func TestSourceInputRejectsOversizeAndUnknownCleanupContents(t *testing.T) {
	ctx := context.Background()
	store, err := NewLocalStore("source-input-bound", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StageSourceInput(ctx, testInputID, strings.NewReader("too long"), 2); !errors.Is(err, ErrObjectTooLarge) {
		t.Fatalf("oversized stage = %v", err)
	}
	token, _ := sourceInputStageToken(testInputID)
	if _, err := os.Lstat(filepath.Join(store.staging, token)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed stage retained bytes: %v", err)
	}
	key, _ := SourceInputObjectKey(testInputID)
	_, objectPath, _ := store.objectPath(key)
	if err := store.ensureObjectParent(objectPath); err != nil {
		t.Fatal(err)
	}
	unknownPath := filepath.Join(filepath.Dir(objectPath), "unowned")
	if err := os.WriteFile(unknownPath, []byte("preserve"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteSourceInput(ctx, testInputID); err == nil {
		t.Fatal("unknown contents silently reclaimed")
	}
	if actual, err := os.ReadFile(unknownPath); err != nil || string(actual) != "preserve" {
		t.Fatalf("unknown file affected: %v", err)
	}
	readOnly, err := NewReadOnlyLocalStore(store.BackendKey(), store.root)
	if err != nil {
		t.Fatal(err)
	}
	if err := readOnly.DeleteSourceInput(ctx, testInputID); !errors.Is(err, ErrReadOnlyStore) {
		t.Fatalf("read-only cleanup = %v", err)
	}
}

func TestSourceInputCleanupRejectsLinksToUnrelatedBytes(t *testing.T) {
	for _, location := range []string{"stage", "object", "parent"} {
		t.Run(location, func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			store, err := NewLocalStore("source-input-links", filepath.Join(root, "objects"))
			if err != nil {
				t.Fatal(err)
			}
			outside := filepath.Join(root, "unrelated")
			if err := os.Mkdir(outside, 0o700); err != nil {
				t.Fatal(err)
			}
			original := filepath.Join(outside, "original")
			if err := os.WriteFile(original, []byte("preserve original"), 0o600); err != nil {
				t.Fatal(err)
			}
			key, _ := SourceInputObjectKey(testInputID)
			_, objectPath, _ := store.objectPath(key)
			if err := store.ensureObjectParent(objectPath); err != nil {
				t.Fatal(err)
			}
			link, target := objectPath, original
			if location == "stage" {
				token, _ := sourceInputStageToken(testInputID)
				link = filepath.Join(store.staging, token)
			} else if location == "parent" {
				link, target = filepath.Dir(objectPath), outside
				if err := os.Remove(link); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(target, link); err != nil {
				t.Skipf("symlink fixture unavailable: %v", err)
			}
			if err := store.DeleteSourceInput(ctx, testInputID); err == nil {
				t.Fatal("cleanup accepted an unowned symbolic link")
			}
			if actual, err := os.ReadFile(original); err != nil || string(actual) != "preserve original" {
				t.Fatalf("unrelated original affected: %v", err)
			}
		})
	}
}

// This reader makes a child process stop after writing a partial input. A real
// kill below bypasses Stage's defer/Abort, exercising discoverable crash bytes.
type interruptedInputReader struct {
	readyPath string
	wrote     bool
}

func (reader *interruptedInputReader) Read(p []byte) (int, error) {
	if !reader.wrote {
		reader.wrote = true
		return copy(p, bytes.Repeat([]byte{'x'}, 4096)), nil
	}
	if err := os.WriteFile(reader.readyPath, []byte("ready"), 0o600); err != nil {
		return 0, err
	}
	select {}
}

func TestSourceInputInterruptedProducerHelper(t *testing.T) {
	root := os.Getenv("CARLINA_INPUT_KILL_TEST_ROOT")
	if root == "" {
		return
	}
	store, err := NewLocalStore("source-input-kill", filepath.Join(root, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.StageSourceInput(context.Background(), testInputID, &interruptedInputReader{readyPath: filepath.Join(root, "ready")}, 8192)
	t.Fatalf("interrupted input helper unexpectedly returned: %v", err)
}

func TestSourceInputKilledProducerLeavesRecoverableStage(t *testing.T) {
	root := t.TempDir()
	command := exec.Command(os.Args[0], "-test.run=^TestSourceInputInterruptedProducerHelper$")
	command.Env = append(os.Environ(), "CARLINA_INPUT_KILL_TEST_ROOT="+root)
	var output bytes.Buffer
	command.Stdout, command.Stderr = &output, &output
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = command.Process.Kill() })
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(root, "ready")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = command.Process.Kill()
			_ = command.Wait()
			t.Fatalf("child did not stage partial input: %s", output.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := command.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := command.Wait(); err == nil {
		t.Fatal("helper exited successfully instead of being killed")
	}
	store, err := NewLocalStore("source-input-kill", filepath.Join(root, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	token, _ := sourceInputStageToken(testInputID)
	stagePath := filepath.Join(store.staging, token)
	if info, err := os.Stat(stagePath); err != nil || info.Size() != 4096 {
		t.Fatalf("partial stage missing or wrong length: %v", err)
	}
	if err := store.DeleteSourceInput(context.Background(), testInputID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stagePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("killed producer's stage survived cleanup: %v", err)
	}
}
