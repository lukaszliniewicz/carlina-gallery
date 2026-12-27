//go:build linux

package identity

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestProtectedArtifactReadRejectsFIFOWithoutBlocking(t *testing.T) {
	t.Parallel()
	fifo := filepath.Join(t.TempDir(), "restore-proof.fifo")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	completed := make(chan error, 1)
	go func() {
		_, err := ReadProtectedArtifact(fifo, 64<<10)
		completed <- err
	}()
	select {
	case err := <-completed:
		if err == nil {
			t.Fatal("ReadProtectedArtifact(FIFO) accepted a FIFO")
		}
	case <-time.After(time.Second):
		t.Fatal("ReadProtectedArtifact(FIFO) blocked")
	}
}

func TestProtectedArtifactWriteRejectsFinalParentDirectorySymlink(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	realParent := filepath.Join(root, "real-parent")
	if err := os.Mkdir(realParent, 0o700); err != nil {
		t.Fatal(err)
	}
	linkedParent := filepath.Join(root, "linked-parent")
	if err := os.Symlink(realParent, linkedParent); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(linkedParent, "restore-proof.json")
	if err := WriteProtectedArtifact(path, []byte("sealed-proof-document"), 64<<10); err == nil ||
		strings.Contains(err.Error(), path) || err.Error() != "protected artifact cannot be written" {
		t.Fatalf("WriteProtectedArtifact(final parent symlink) = %v, want redacted directory-sync failure", err)
	}
	info, err := os.Stat(filepath.Join(realParent, "restore-proof.json"))
	if err != nil {
		t.Fatalf("proof was not created before directory-sync rejection: %v", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("proof after directory-sync rejection = mode %v, want regular 0600", info.Mode())
	}
}
