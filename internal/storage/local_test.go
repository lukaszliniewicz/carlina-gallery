package storage

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPrepareLocalDirectory(t *testing.T) {
	t.Parallel()

	directory := filepath.Join(t.TempDir(), "nested", "derivatives")
	if err := PrepareLocalDirectory(directory); err != nil {
		t.Fatalf("PrepareLocalDirectory() error = %v", err)
	}
	info, err := os.Stat(directory)
	if err != nil || !info.IsDir() {
		t.Fatalf("prepared path is not a directory: info=%v err=%v", info, err)
	}
}

func TestPrepareLocalDirectoryRejectsFileParent(t *testing.T) {
	t.Parallel()

	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := PrepareLocalDirectory(filepath.Join(file, "child")); err == nil {
		t.Fatal("PrepareLocalDirectory() error = nil, want failure")
	}
}

func TestProbeLocalDirectoryRejectsMissingPath(t *testing.T) {
	t.Parallel()

	if err := ProbeLocalDirectory(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("ProbeLocalDirectory() error = nil, want failure")
	}
}
