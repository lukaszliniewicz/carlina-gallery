package identity

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"runtime"
	"strings"
)

const (
	maximumCredentialKeyFileBytes     int64 = 4096
	maximumPreviousKeyManifestBytes   int64 = 64 << 10
	maximumPreviousKeyManifestEntries       = maximumPreviousCredentialKeys
)

var (
	errProtectedCredentialReferenceOpen       = errors.New("open protected credential reference")
	errProtectedCredentialReferenceChanged    = errors.New("protected credential reference changed while opening")
	errProtectedCredentialReferenceNotRegular = errors.New("protected credential reference is not a regular file")
)

// readProtectedCredentialReference opens a bounded, service-private file
// without returning its host path or operating-system error text. Linux and
// WSL2 use a no-follow, nonblocking descriptor opener; other platforms use a
// conservative pre/post identity check implemented in the platform file.
func readProtectedCredentialReference(reference string, maximum int64) ([]byte, error) {
	return readProtectedCredentialReferenceWithReader(reference, maximum, readBoundedProtectedCredentialReference)
}

// readProtectedCredentialReferenceWithReader keeps the file-read operation as
// a narrow internal seam. Production supplies readBoundedProtectedCredentialReference;
// focused tests use it to mutate an already-open regular file deterministically
// between reading and the post-read descriptor verification.
func readProtectedCredentialReferenceWithReader(
	reference string,
	maximum int64,
	read func(io.Reader, int64) ([]byte, error),
) ([]byte, error) {
	if maximum < 1 {
		return nil, errors.New("protected credential reference size limit is invalid")
	}
	if read == nil {
		return nil, errors.New("protected credential reference reader is not configured")
	}
	if reference == "" || strings.TrimSpace(reference) != reference {
		return nil, errors.New("credential key reference is not configured")
	}

	expected, err := os.Lstat(reference)
	if err != nil {
		return nil, fmt.Errorf("credential key reference cannot be inspected: %w", reasonWithoutPath(err))
	}
	if !validProtectedCredentialReference(expected, maximum) {
		return nil, errors.New("credential key reference must be a sufficiently private regular file within its size limit")
	}

	file, opened, err := openProtectedCredentialReference(reference, expected)
	if err != nil {
		switch {
		case errors.Is(err, errProtectedCredentialReferenceNotRegular):
			return nil, errors.New("credential key reference must be a sufficiently private regular file within its size limit")
		case errors.Is(err, errProtectedCredentialReferenceChanged):
			return nil, errors.New("credential key reference changed while opening")
		default:
			return nil, fmt.Errorf("credential key reference cannot be opened: %w", reasonWithoutPath(err))
		}
	}
	defer file.Close() //nolint:errcheck
	if !validProtectedCredentialReference(opened, maximum) || !sameProtectedCredentialReference(expected, opened) {
		return nil, errors.New("credential key reference changed while opening")
	}

	contents, err := read(file, maximum)
	if err != nil {
		wipeSecretBytes(contents)
		return nil, fmt.Errorf("credential key reference cannot be read: %w", reasonWithoutPath(err))
	}
	if int64(len(contents)) > maximum {
		wipeSecretBytes(contents)
		return nil, errors.New("credential key reference exceeds its size limit")
	}
	// Replay the bounded descriptor contents before relying on filesystem
	// metadata. Some Linux filesystems expose coarse timestamp granularity, so
	// an in-place same-size write can otherwise evade the pre/post identity,
	// size, mode, mtime, and ctime checks below. The comparison is deliberately
	// constant-time for equal-sized credential material and the verification
	// buffer is wiped on every path.
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		wipeSecretBytes(contents)
		return nil, errors.New("credential key reference cannot be reread")
	}
	verification, err := readBoundedProtectedCredentialReference(file, maximum)
	if err != nil {
		wipeSecretBytes(contents)
		wipeSecretBytes(verification)
		return nil, errors.New("credential key reference cannot be reread")
	}
	matchingContents := len(contents) == len(verification) &&
		subtle.ConstantTimeCompare(contents, verification) == 1
	wipeSecretBytes(verification)
	if !matchingContents {
		wipeSecretBytes(contents)
		return nil, errors.New("credential key reference contents changed while reading")
	}
	afterRead, err := file.Stat()
	if err != nil {
		wipeSecretBytes(contents)
		return nil, errors.New("credential key reference cannot be inspected after reading")
	}
	if !validProtectedCredentialReference(afterRead, maximum) ||
		!sameProtectedCredentialReference(expected, afterRead) ||
		!sameProtectedCredentialReference(opened, afterRead) ||
		int64(len(contents)) != opened.Size() || int64(len(contents)) != afterRead.Size() {
		wipeSecretBytes(contents)
		return nil, errors.New("credential key reference changed while reading")
	}
	return contents, nil
}

// reasonWithoutPath keeps why a file operation failed, for example "permission
// denied", and leaves out where the key is stored.
func reasonWithoutPath(err error) error {
	var pathError *fs.PathError
	if errors.As(err, &pathError) {
		return pathError.Err
	}
	return err
}

func readBoundedProtectedCredentialReference(reader io.Reader, maximum int64) ([]byte, error) {
	return io.ReadAll(io.LimitReader(reader, maximum+1))
}

func validProtectedCredentialReference(info os.FileInfo, maximum int64) bool {
	if info == nil || !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > maximum {
		return false
	}
	// Windows does not expose a portable ACL privacy bit through FileMode. The
	// non-Linux opener remains deliberately conservative (pre/post identity and
	// type validation), but does not claim the Linux/WSL2 atomic no-follow,
	// nonblocking guarantee or Windows ACL qualification.
	return runtime.GOOS == "windows" || info.Mode().Perm()&0o077 == 0
}

// sameProtectedCredentialReference compares all portable metadata that can
// reveal a replacement or in-place write. Platform files add ctime where it is
// a reliable descriptor-visible fact. This detects changes around the bounded
// read; it does not make mutable files or non-Linux opens atomic.
func sameProtectedCredentialReference(first, second os.FileInfo) bool {
	return first != nil && second != nil && os.SameFile(first, second) &&
		first.Mode() == second.Mode() && first.Size() == second.Size() &&
		first.ModTime().Equal(second.ModTime()) && sameProtectedCredentialReferencePlatformMetadata(first, second)
}
