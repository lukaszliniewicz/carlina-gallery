//go:build linux

package mcpbridge

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestConnectionFileSaveLoadAndPrivacy(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "connection.json")
	want := testConnection("https://gallery.example")
	if err := SaveConnection(path, want); err != nil {
		t.Fatal("SaveConnection rejected a valid connection")
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal("stat saved connection")
	}
	if info.Mode().Perm() != 0600 {
		t.Fatal("saved connection permissions are not 0600")
	}
	got, err := LoadConnection(path)
	if err != nil {
		t.Fatal("LoadConnection rejected saved connection")
	}
	if got.Version != want.Version || got.Endpoint != want.Endpoint || got.AccessID != want.AccessID ||
		got.LibraryID != want.LibraryID || got.Token != want.Token || !got.ExpiresAt.Equal(want.ExpiresAt) {
		t.Fatal("loaded connection differs from saved connection")
	}
	if err := SaveConnection(path, testConnection("https://other.example")); err == nil {
		t.Fatal("SaveConnection replaced an existing file")
	}
	infoAfter, err := os.Lstat(path)
	if err != nil || !os.SameFile(info, infoAfter) {
		t.Fatal("failed save changed the existing connection file")
	}
	if err := os.Chmod(path, 0400); err != nil {
		t.Fatal("make connection read-only")
	}
	if _, err := LoadConnection(path); err != nil {
		t.Fatal("LoadConnection rejected owner-readable 0400 file")
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal("make connection public-readable")
	}
	if _, err := LoadConnection(path); err == nil {
		t.Fatal("LoadConnection accepted a non-private file")
	}
}

func TestConnectionFileRejectsSymlinkAndFIFO(t *testing.T) {
	directory := t.TempDir()
	validPath := filepath.Join(directory, "valid.json")
	if err := SaveConnection(validPath, testConnection("https://gallery.example")); err != nil {
		t.Fatal("SaveConnection rejected a valid connection")
	}
	symlinkPath := filepath.Join(directory, "symlink.json")
	if err := os.Symlink(validPath, symlinkPath); err != nil {
		t.Fatal("create test symlink")
	}
	if _, err := LoadConnection(symlinkPath); err == nil {
		t.Fatal("LoadConnection followed a final symlink")
	}
	fifoPath := filepath.Join(directory, "connection.fifo")
	if err := syscall.Mkfifo(fifoPath, 0600); err != nil {
		t.Fatal("create test FIFO")
	}
	if _, err := LoadConnection(fifoPath); err == nil {
		t.Fatal("LoadConnection accepted a FIFO")
	}
}

func TestConnectionFileStrictJSONAndSizeLimit(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "connection.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"unknown":"field"}`), 0600); err != nil {
		t.Fatal("write malformed connection fixture")
	}
	if _, err := LoadConnection(path); err == nil {
		t.Fatal("LoadConnection accepted an unknown JSON field")
	}
	if err := os.WriteFile(path, []byte(strings.Repeat("x", maxConnectionBytes+1)), 0600); err != nil {
		t.Fatal("write oversized connection fixture")
	}
	if _, err := LoadConnection(path); err == nil {
		t.Fatal("LoadConnection accepted an oversized file")
	}
}

func TestConnectionFileRequiresAbsolutePath(t *testing.T) {
	if _, err := LoadConnection("relative.json"); err == nil {
		t.Fatal("LoadConnection accepted a relative path")
	}
	if err := SaveConnection("relative.json", testConnection("https://gallery.example")); err == nil {
		t.Fatal("SaveConnection accepted a relative path")
	}
}

func TestSaveConnectionDoesNotCreateFileForInvalidCredential(t *testing.T) {
	path := filepath.Join(t.TempDir(), "connection.json")
	connection := testConnection("https://gallery.example")
	connection.Token = "not-a-token"
	if err := SaveConnection(path, connection); err == nil {
		t.Fatal("SaveConnection accepted an invalid credential")
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("SaveConnection created a file before credential validation")
	}
}
