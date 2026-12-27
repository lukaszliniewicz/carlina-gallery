//go:build linux

package providers

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"golang.org/x/sys/unix"
)

func TestProviderReferenceReadersRejectFIFOWithoutBlocking(t *testing.T) {
	directory := t.TempDir()
	fifo := filepath.Join(directory, "provider-reference.fifo")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}

	assertCompletesPromptly(t, func() error {
		_, err := readProviderBearerFile(fifo)
		return err
	}, "provider secret reference")
	assertCompletesPromptly(t, func() error {
		_, err := LoadManifest(fifo)
		return err
	}, "embedding provider manifest")
	assertCompletesPromptly(t, func() error {
		_, err := readProtectedFile(fifo, 128<<10)
		return err
	}, "provider credential reference")

	// Exercise the Linux descriptor opener directly: O_NONBLOCK must keep a
	// FIFO substituted after prevalidation from blocking in open(2), and fstat
	// must reject it before a caller can read from the descriptor.
	info, err := os.Lstat(fifo)
	if err != nil {
		t.Fatal(err)
	}
	completed := make(chan error, 1)
	go func() {
		file, _, openErr := openProviderRegularReference(fifo, info)
		if file != nil {
			_ = file.Close()
		}
		completed <- openErr
	}()
	select {
	case openErr := <-completed:
		if !errors.Is(openErr, errProviderReferenceNotRegular) {
			t.Fatalf("openProviderRegularReference(FIFO) error = %v, want regular-file rejection", openErr)
		}
	case <-time.After(time.Second):
		t.Fatal("openProviderRegularReference(FIFO) blocked")
	}
}

func TestProviderReferenceOpenRejectsDeterministicReplacement(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "provider-reference")
	writeProtectedTestFile(t, path, []byte(strings.Repeat("r", minimumBearerSecretBytes)))
	expected, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}

	completed := make(chan error, 1)
	go func() {
		file, _, openErr := openProviderRegularReference(path, expected)
		if file != nil {
			_ = file.Close()
		}
		completed <- openErr
	}()
	select {
	case openErr := <-completed:
		if !errors.Is(openErr, errProviderReferenceNotRegular) {
			t.Fatalf("openProviderRegularReference(replaced FIFO) error = %v, want regular-file rejection", openErr)
		}
	case <-time.After(time.Second):
		t.Fatal("openProviderRegularReference(replaced FIFO) blocked")
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(directory, "provider-reference.target")
	writeProtectedTestFile(t, target, []byte(strings.Repeat("t", minimumBearerSecretBytes)))
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	file, _, openErr := openProviderRegularReference(path, expected)
	if file != nil {
		_ = file.Close()
		t.Fatal("openProviderRegularReference() followed a replaced symbolic link")
	}
	if openErr == nil {
		t.Fatal("openProviderRegularReference() accepted a replaced symbolic link")
	}

	manifestPath := writeLegacyImportManifest(t, directory,
		testManifest("http://127.0.0.1:18096", search.ProviderOpenCLIP))
	manifestLink := filepath.Join(directory, "providers-link.json")
	if err := os.Symlink(manifestPath, manifestLink); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadManifest(manifestLink); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("LoadManifest(symbolic link) error = %v, want regular-file rejection", err)
	}
}

func assertCompletesPromptly(t *testing.T, call func() error, want string) {
	t.Helper()
	completed := make(chan error, 1)
	go func() { completed <- call() }()
	select {
	case err := <-completed:
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("FIFO reader error = %v, want %q", err, want)
		}
	case <-time.After(time.Second):
		t.Fatalf("FIFO reader did not complete within one second")
	}
}
