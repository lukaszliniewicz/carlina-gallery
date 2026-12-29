package upload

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
	"time"
)

func TestSpoolReceiveOpenReplayAndConflict(t *testing.T) {
	spool := newTestSpool(t)
	token := newTestSpoolToken(t)
	contents := []byte("durable browser upload")

	first, err := spool.Receive(context.Background(), token, bytes.NewReader(contents), 1024)
	if err != nil {
		t.Fatalf("Receive(first) error = %v", err)
	}
	if first.Token != token || first.Bytes != int64(len(contents)) || first.SHA256 != digestSpoolTestBytes(contents) {
		t.Fatalf("Receive(first) = %#v", first)
	}
	info, err := os.Lstat(filepath.Join(spool.root, token))
	if err != nil || !validSpoolFile(info) {
		t.Fatalf("published spool file = %#v, %v", info, err)
	}

	file, err := spool.Open(context.Background(), first)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	observed, readErr := io.ReadAll(file)
	closeErr := file.Close()
	if readErr != nil || closeErr != nil || !bytes.Equal(observed, contents) {
		t.Fatalf("Open() bytes=%q read=%v close=%v", observed, readErr, closeErr)
	}

	replayed, err := spool.Receive(context.Background(), token, bytes.NewReader(contents), 1024)
	if err != nil {
		t.Fatalf("Receive(exact replay) error = %v", err)
	}
	if replayed != first {
		t.Fatalf("Receive(exact replay) = %#v, want %#v", replayed, first)
	}
	if _, err := spool.Receive(context.Background(), token, strings.NewReader("different bytes"), 1024); !errors.Is(err, ErrConflict) {
		t.Fatalf("Receive(different replay) error = %v, want ErrConflict", err)
	}
	file, err = spool.Open(context.Background(), first)
	if err != nil {
		t.Fatalf("Open(after conflict) error = %v", err)
	}
	observed, readErr = io.ReadAll(file)
	closeErr = file.Close()
	if readErr != nil || closeErr != nil || !bytes.Equal(observed, contents) {
		t.Fatalf("Open(after conflict) bytes=%q read=%v close=%v", observed, readErr, closeErr)
	}
}

func TestSpoolReceiveRecognizesCrashLikeExactObject(t *testing.T) {
	spool := newTestSpool(t)
	token := newTestSpoolToken(t)
	contents := []byte("already durable before restart")
	if err := os.WriteFile(filepath.Join(spool.root, token), contents, spoolFileMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(spool.root, token), spoolFileMode); err != nil {
		t.Fatal(err)
	}

	object, err := spool.Receive(context.Background(), token, bytes.NewReader(contents), 1024)
	if err != nil {
		t.Fatalf("Receive(crash-like replay) error = %v", err)
	}
	if object.SHA256 != digestSpoolTestBytes(contents) || object.Bytes != int64(len(contents)) {
		t.Fatalf("Receive(crash-like replay) = %#v", object)
	}
}

func TestSpoolRejectsRootAndObjectFilesystemProblems(t *testing.T) {
	parent := t.TempDir()
	wrongModeRoot := filepath.Join(parent, "wrong-mode")
	if err := os.Mkdir(wrongModeRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(wrongModeRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := NewSpool(wrongModeRoot); !errors.Is(err, ErrSpoolUnavailable) {
		t.Fatalf("NewSpool(wrong mode) error = %v, want ErrSpoolUnavailable", err)
	}

	targetRoot := filepath.Join(parent, "target")
	if err := os.Mkdir(targetRoot, spoolDirectoryMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetRoot, filepath.Join(parent, "symlink")); err != nil {
		t.Fatal(err)
	}
	if _, err := NewSpool(filepath.Join(parent, "symlink")); !errors.Is(err, ErrSpoolUnavailable) {
		t.Fatalf("NewSpool(symlink) error = %v, want ErrSpoolUnavailable", err)
	}

	spool := newTestSpool(t)
	token := newTestSpoolToken(t)
	contents := []byte("not private")
	object := SpoolObject{Token: token, Bytes: int64(len(contents)), SHA256: digestSpoolTestBytes(contents)}
	path := filepath.Join(spool.root, token)
	if err := os.WriteFile(path, contents, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := spool.Open(context.Background(), object); !errors.Is(err, ErrSpoolUnavailable) {
		t.Fatalf("Open(wrong mode) error = %v, want ErrSpoolUnavailable", err)
	}
	if err := spool.Remove(context.Background(), token); !errors.Is(err, ErrSpoolUnavailable) {
		t.Fatalf("Remove(wrong mode) error = %v, want ErrSpoolUnavailable", err)
	}
}

func TestSpoolRejectsSymlinkAndWrongFacts(t *testing.T) {
	spool := newTestSpool(t)
	token := newTestSpoolToken(t)
	target := filepath.Join(t.TempDir(), "target")
	contents := []byte("outside spool")
	if err := os.WriteFile(target, contents, spoolFileMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(spool.root, token)); err != nil {
		t.Fatal(err)
	}
	object := SpoolObject{Token: token, Bytes: int64(len(contents)), SHA256: digestSpoolTestBytes(contents)}
	if _, err := spool.Open(context.Background(), object); !errors.Is(err, ErrSpoolUnavailable) {
		t.Fatalf("Open(symlink) error = %v, want ErrSpoolUnavailable", err)
	}
	if err := spool.Remove(context.Background(), token); !errors.Is(err, ErrSpoolUnavailable) {
		t.Fatalf("Remove(symlink) error = %v, want ErrSpoolUnavailable", err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("symlink target was touched: %v", err)
	}

	object, err := spool.Receive(context.Background(), newTestSpoolToken(t), bytes.NewReader([]byte("facts")), 1024)
	if err != nil {
		t.Fatal(err)
	}
	object.SHA256 = strings.Repeat("0", 64)
	if _, err := spool.Open(context.Background(), object); !errors.Is(err, ErrSpoolCorrupt) {
		t.Fatalf("Open(wrong digest) error = %v, want ErrSpoolCorrupt", err)
	}
}

func TestSpoolBoundsCancellationOpenAndRemove(t *testing.T) {
	spool := newTestSpool(t)
	tooLargeToken := newTestSpoolToken(t)
	if _, err := spool.Receive(context.Background(), tooLargeToken, strings.NewReader("four"), 3); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("Receive(oversize) error = %v, want ErrTooLarge", err)
	}
	if _, err := os.Lstat(filepath.Join(spool.root, tooLargeToken)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("oversize upload published a final spool file: %v", err)
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := spool.Receive(cancelled, newTestSpoolToken(t), strings.NewReader("cancelled"), 1024); !errors.Is(err, context.Canceled) {
		t.Fatalf("Receive(cancelled) error = %v, want context.Canceled", err)
	}
	partialContext, cancelPartial := context.WithCancel(context.Background())
	partialToken := newTestSpoolToken(t)
	if _, err := spool.Receive(partialContext, partialToken, &cancelAfterFirstRead{cancel: cancelPartial}, 1024); !errors.Is(err, context.Canceled) {
		t.Fatalf("Receive(partial cancellation) error = %v, want context.Canceled", err)
	}
	if _, err := os.Lstat(filepath.Join(spool.root, partialToken)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial cancellation published a final spool file: %v", err)
	}

	contents := []byte("remove me")
	object, err := spool.Receive(context.Background(), newTestSpoolToken(t), bytes.NewReader(contents), 1024)
	if err != nil {
		t.Fatal(err)
	}
	if err := spool.Remove(context.Background(), object.Token); err != nil {
		t.Fatalf("Remove() error = %v", err)
	}
	if err := spool.Remove(context.Background(), object.Token); err != nil {
		t.Fatalf("Remove(idempotent) error = %v", err)
	}
	if _, err := spool.Open(context.Background(), object); !errors.Is(err, ErrSpoolMissing) {
		t.Fatalf("Open(removed) error = %v, want ErrSpoolMissing", err)
	}
}

func TestSpoolRemovesOnlyWhatNobodyUses(t *testing.T) {
	spool := newTestSpool(t)
	receive := func(token string) {
		t.Helper()
		if _, err := spool.Receive(context.Background(), token, strings.NewReader("a photo"), 1024); err != nil {
			t.Fatal(err)
		}
	}
	old, sentAgain, fresh := newTestSpoolToken(t), newTestSpoolToken(t), newTestSpoolToken(t)
	receive(old)
	receive(sentAgain)
	half, halfPath, err := spool.createTemporary(newTestSpoolToken(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := half.Close(); err != nil {
		t.Fatal(err)
	}
	notes := filepath.Join(spool.root, "notes.txt")
	if err := os.WriteFile(notes, []byte("of somebody else"), spoolFileMode); err != nil {
		t.Fatal(err)
	}
	yesterday := time.Now().Add(-24 * time.Hour)
	for _, path := range []string{filepath.Join(spool.root, old), filepath.Join(spool.root, sentAgain), halfPath, notes} {
		if err := os.Chtimes(path, yesterday, yesterday); err != nil {
			t.Fatal(err)
		}
	}
	receive(sentAgain)
	receive(fresh)
	if err := spool.RemoveUnused(context.Background(), time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(spool.root)
	if err != nil {
		t.Fatal(err)
	}
	left := map[string]bool{}
	for _, entry := range entries {
		left[entry.Name()] = true
	}
	if len(left) != 3 || !left[sentAgain] || !left[fresh] || !left["notes.txt"] {
		t.Fatalf("left are %v", left)
	}
}

// Somebody sends a file again just when it is about to be deleted.
func TestSpoolKeepsWhatIsUsedAgain(t *testing.T) {
	spool, token := newTestSpool(t), newTestSpoolToken(t)
	if _, err := spool.Receive(context.Background(), token, strings.NewReader("a photo"), 1024); err != nil {
		t.Fatal(err)
	}
	path, yesterday := filepath.Join(spool.root, token), time.Now().Add(-24*time.Hour)
	if err := os.Chtimes(path, yesterday, yesterday); err != nil {
		t.Fatal(err)
	}
	spool.unused.RLock()
	removed := make(chan error)
	go func() { removed <- spool.RemoveUnused(context.Background(), time.Now().Add(-time.Hour)) }()
	select {
	case err := <-removed:
		t.Errorf("nobody has waited: %v", err)
		spool.unused.RUnlock()
		return
	case <-time.After(50 * time.Millisecond):
	}
	if err := os.Chtimes(path, time.Time{}, time.Now()); err != nil {
		t.Fatal(err)
	}
	spool.unused.RUnlock()
	if err := <-removed; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("the file is gone: %v", err)
	}
}

func newTestSpool(t *testing.T) *Spool {
	t.Helper()
	spool, err := NewSpool(filepath.Join(t.TempDir(), "spool"))
	if err != nil {
		t.Fatalf("NewSpool() error = %v", err)
	}
	return spool
}

func newTestSpoolToken(t *testing.T) string {
	t.Helper()
	token, err := NewSpoolToken()
	if err != nil {
		t.Fatalf("NewSpoolToken() error = %v", err)
	}
	if !validSpoolToken(token) {
		t.Fatalf("NewSpoolToken() = %q", token)
	}
	return token
}

func digestSpoolTestBytes(contents []byte) string {
	digest := sha256.Sum256(contents)
	return hex.EncodeToString(digest[:])
}

type cancelAfterFirstRead struct {
	cancel func()
	read   bool
}

func (reader *cancelAfterFirstRead) Read(buffer []byte) (int, error) {
	if reader.read {
		return 0, io.EOF
	}
	reader.read = true
	reader.cancel()
	copy(buffer, "partial")
	return len("partial"), nil
}
