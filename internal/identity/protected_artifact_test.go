package identity

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProtectedArtifactWriteIsExclusivePrivateAndReadable(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "restore-proof.json")
	contents := []byte("sealed-proof-document")
	if err := WriteProtectedArtifact(path, contents, 64<<10); err != nil {
		t.Fatalf("WriteProtectedArtifact() = %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || info.Size() != int64(len(contents)) {
		t.Fatalf("protected artifact = mode %v size %d, want regular 0600 and size %d", info.Mode(), info.Size(), len(contents))
	}
	read, err := ReadProtectedArtifact(path, 64<<10)
	if err != nil {
		t.Fatalf("ReadProtectedArtifact() = %v", err)
	}
	if string(read) != string(contents) {
		t.Fatalf("ReadProtectedArtifact() = %q, want %q", read, contents)
	}
	wipeSecretBytes(read)

	if err := WriteProtectedArtifact(path, []byte("replacement"), 64<<10); err == nil || strings.Contains(err.Error(), path) {
		t.Fatalf("WriteProtectedArtifact(existing) = %v, want redacted no-clobber error", err)
	}
	preserved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(preserved) != string(contents) {
		t.Fatalf("existing artifact was overwritten: %q", preserved)
	}
}

func TestProtectedArtifactRejectsInvalidPathsAndSymlinks(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	for _, path := range []string{"", "relative-proof", directory + "/../" + filepath.Base(directory) + "/proof"} {
		if err := WriteProtectedArtifact(path, []byte("proof"), 64<<10); err == nil {
			t.Fatalf("WriteProtectedArtifact(%q) accepted invalid path", path)
		}
		if _, err := ReadProtectedArtifact(path, 64<<10); err == nil {
			t.Fatalf("ReadProtectedArtifact(%q) accepted invalid path", path)
		}
	}
	target := filepath.Join(directory, "target")
	if err := os.WriteFile(target, []byte("target"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(directory, "proof-link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadProtectedArtifact(link, 64<<10); err == nil || strings.Contains(err.Error(), link) {
		t.Fatalf("ReadProtectedArtifact(symlink) = %v, want redacted rejection", err)
	}
	if err := WriteProtectedArtifact(link, []byte("proof"), 64<<10); err == nil || strings.Contains(err.Error(), link) {
		t.Fatalf("WriteProtectedArtifact(symlink) = %v, want redacted rejection", err)
	}
	wrongMode := filepath.Join(directory, "wrong-mode")
	if err := os.WriteFile(wrongMode, []byte("proof"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(wrongMode, 0o400); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadProtectedArtifact(wrongMode, 64<<10); err == nil || strings.Contains(err.Error(), wrongMode) {
		t.Fatalf("ReadProtectedArtifact(0400) = %v, want redacted exact-mode rejection", err)
	}
}

func TestProtectedArtifactWriteRejectsDirectorySyncFailure(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "restore-proof.json")
	directorySyncErr := errors.New("directory sync failed")
	calledWith := ""
	err := writeProtectedArtifact(path, []byte("sealed-proof-document"), 64<<10, func(directory string) error {
		calledWith = directory
		return directorySyncErr
	})
	if err == nil || strings.Contains(err.Error(), path) || err.Error() != "protected artifact cannot be written" {
		t.Fatalf("writeProtectedArtifact(directory sync failure) = %v, want redacted failure", err)
	}
	if calledWith != filepath.Dir(path) {
		t.Fatalf("directory sync path = %q, want %q", calledWith, filepath.Dir(path))
	}
	info, statErr := os.Stat(path)
	if statErr != nil {
		t.Fatalf("artifact missing after directory sync failure: %v", statErr)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || info.Size() != int64(len("sealed-proof-document")) {
		t.Fatalf("artifact after directory sync failure = mode %v size %d, want regular 0600 with expected size", info.Mode(), info.Size())
	}
}
