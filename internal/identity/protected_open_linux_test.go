//go:build linux

package identity

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestProtectedCredentialReferenceRejectsFIFOWithoutBlocking(t *testing.T) {
	directory := t.TempDir()
	fifo := filepath.Join(directory, "credential-key.fifo")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}

	completed := make(chan error, 1)
	go func() {
		_, err := readProtectedCredentialReference(fifo, maximumCredentialKeyFileBytes)
		completed <- err
	}()
	select {
	case err := <-completed:
		if err == nil || !strings.Contains(err.Error(), "credential key reference") || strings.Contains(err.Error(), fifo) {
			t.Fatalf("readProtectedCredentialReference(FIFO) error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("readProtectedCredentialReference(FIFO) blocked")
	}

	expected, err := os.Lstat(fifo)
	if err != nil {
		t.Fatal(err)
	}
	file, _, err := openProtectedCredentialReference(fifo, expected)
	if file != nil {
		_ = file.Close()
		t.Fatal("openProtectedCredentialReference(FIFO) accepted special file")
	}
	if !errors.Is(err, errProtectedCredentialReferenceNotRegular) {
		t.Fatalf("openProtectedCredentialReference(FIFO) error = %v", err)
	}
}

func TestProtectedCredentialReferenceRejectsRacedSymlink(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "credential-key")
	if err := os.WriteFile(path, bytes32(0x41), 0o600); err != nil {
		t.Fatal(err)
	}
	expected, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(directory, "credential-key.target")
	if err := os.WriteFile(target, bytes32(0x42), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	file, _, err := openProtectedCredentialReference(path, expected)
	if file != nil {
		_ = file.Close()
		t.Fatal("openProtectedCredentialReference() followed a symlink")
	}
	if err == nil {
		t.Fatal("openProtectedCredentialReference() accepted a raced symlink")
	}
}

func TestProtectedCredentialReferenceRejectsInPlaceMutationDuringRead(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "credential-key")
	if err := os.WriteFile(path, bytes32(0x41), 0o600); err != nil {
		t.Fatal(err)
	}
	contents, err := readProtectedCredentialReferenceWithReader(path, maximumCredentialKeyFileBytes,
		func(reader io.Reader, maximum int64) ([]byte, error) {
			read, readErr := readBoundedProtectedCredentialReference(reader, maximum)
			if readErr != nil {
				return read, readErr
			}
			if writeErr := os.WriteFile(path, bytes32(0x42), 0o600); writeErr != nil {
				wipeSecretBytes(read)
				return nil, writeErr
			}
			return read, nil
		})
	if err == nil || !strings.Contains(err.Error(), "contents changed while reading") || strings.Contains(err.Error(), path) {
		wipeSecretBytes(contents)
		t.Fatalf("in-place mutation error = %v, want redacted post-read rejection", err)
	}
	if contents != nil {
		t.Fatal("in-place mutation returned protected contents")
	}
}

func bytes32(value byte) []byte {
	result := make([]byte, 32)
	for index := range result {
		result[index] = value
	}
	return result
}
