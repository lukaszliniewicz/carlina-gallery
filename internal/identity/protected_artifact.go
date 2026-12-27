package identity

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// ReadProtectedArtifact reads an operator-created protected artifact without
// exposing its path or operating-system error details. The artifact must be a
// bounded, regular, sufficiently private file. Linux additionally opens it
// with no-follow and nonblocking descriptor flags.
func ReadProtectedArtifact(reference string, maximum int64) ([]byte, error) {
	if !validProtectedArtifactReference(reference) {
		return nil, errors.New("protected artifact input is invalid")
	}
	expected, err := os.Lstat(reference)
	if err != nil || !validProtectedArtifactInfo(expected, maximum) {
		return nil, errors.New("protected artifact cannot be read")
	}
	contents, err := readProtectedCredentialReference(reference, maximum)
	if err != nil {
		return nil, errors.New("protected artifact cannot be read")
	}
	after, err := os.Lstat(reference)
	if err != nil || !validProtectedArtifactInfo(after, maximum) || !sameProtectedCredentialReference(expected, after) {
		wipeSecretBytes(contents)
		return nil, errors.New("protected artifact cannot be read")
	}
	return contents, nil
}

// WriteProtectedArtifact creates a new mode-0600 protected artifact and
// fsyncs both its contents and, where supported, its containing directory. It
// never replaces an existing path. If a write or sync fails, the exclusive
// file is deliberately left in place: callers must treat it as invalid and
// choose a new path rather than risk clobbering an artifact they did not
// create.
func WriteProtectedArtifact(reference string, contents []byte, maximum int64) error {
	return writeProtectedArtifact(reference, contents, maximum, syncProtectedArtifactDirectory)
}

// writeProtectedArtifact keeps the directory durability step as a narrow,
// argument-local seam for focused failure-path testing. Production always uses
// syncProtectedArtifactDirectory.
func writeProtectedArtifact(
	reference string,
	contents []byte,
	maximum int64,
	syncDirectory func(string) error,
) error {
	if !validProtectedArtifactReference(reference) || maximum < 1 || int64(len(contents)) > maximum || syncDirectory == nil {
		return errors.New("protected artifact input is invalid")
	}

	file, err := createProtectedArtifact(reference)
	if err != nil {
		return errors.New("protected artifact cannot be created")
	}
	closed := false
	defer func() {
		if !closed {
			_ = file.Close()
		}
	}()

	initial, err := file.Stat()
	if err != nil || !initial.Mode().IsRegular() || initial.Mode().Perm() != 0o600 || initial.Size() != 0 {
		return errors.New("protected artifact cannot be created")
	}
	if err := writeAllProtectedArtifact(file, contents); err != nil {
		return errors.New("protected artifact cannot be written")
	}
	if err := file.Sync(); err != nil {
		return errors.New("protected artifact cannot be written")
	}
	final, err := file.Stat()
	if err != nil || !final.Mode().IsRegular() || final.Mode().Perm() != 0o600 ||
		!os.SameFile(initial, final) || final.Size() != int64(len(contents)) {
		return errors.New("protected artifact cannot be written")
	}
	if err := file.Close(); err != nil {
		return errors.New("protected artifact cannot be written")
	}
	closed = true
	if err := syncDirectory(filepath.Dir(reference)); err != nil {
		return errors.New("protected artifact cannot be written")
	}
	return nil
}

func validProtectedArtifactReference(reference string) bool {
	return reference != "" && strings.TrimSpace(reference) == reference &&
		filepath.IsAbs(reference) && filepath.Clean(reference) == reference
}

func validProtectedArtifactInfo(info os.FileInfo, maximum int64) bool {
	return info != nil && info.Mode().IsRegular() && info.Mode().Perm() == 0o600 &&
		info.Size() >= 0 && info.Size() <= maximum
}

func writeAllProtectedArtifact(file *os.File, contents []byte) error {
	for len(contents) != 0 {
		written, err := file.Write(contents)
		if err != nil {
			return err
		}
		if written == 0 {
			return io.ErrShortWrite
		}
		contents = contents[written:]
	}
	return nil
}
