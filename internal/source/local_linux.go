//go:build linux

package source

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

type linuxRootHandle struct {
	fd       int
	identity localIdentity
}

type localIdentity struct {
	mode        uint16
	mountID     uint64
	deviceMajor uint32
	deviceMinor uint32
	inode       uint64
	birthSec    int64
	birthNsec   uint32
	birthKnown  bool
	size        int64
	mtimeSec    int64
	mtimeNsec   uint32
	ctimeSec    int64
	ctimeNsec   uint32
}

func openLocalRoot(canonicalPath string) (localRootHandle, string, error) {
	// Resolve the complete configured path beneath a stable root descriptor in
	// one kernel operation. O_NOFOLLOW alone protects only the final component;
	// an operator-approved source may live below an ancestor writable by a
	// different host user, so a preflight Lstat walk is not an authority fence.
	rootFD, err := unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, "", localUnixError(err)
	}
	defer unix.Close(rootFD) //nolint:errcheck
	relative := strings.TrimPrefix(canonicalPath, "/")
	if relative == "" {
		return nil, "", ErrLocalUnsafe
	}
	fd, err := unix.Openat2(rootFD, relative, &unix.OpenHow{
		Flags: unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOFOLLOW,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_MAGICLINKS |
			unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return nil, "", localUnixError(err)
	}
	identity, err := localIdentityForFD(fd)
	if err != nil {
		_ = unix.Close(fd)
		return nil, "", err
	}
	if !isDirectory(identity) {
		_ = unix.Close(fd)
		return nil, "", ErrLocalUnsafe
	}
	return &linuxRootHandle{fd: fd, identity: identity}, identity.rootFingerprintPart(), nil
}

func (root *linuxRootHandle) close() error {
	if root == nil || root.fd < 0 {
		return nil
	}
	err := unix.Close(root.fd)
	root.fd = -1
	return err
}

func (root *linuxRootHandle) list(canonicalPath string, maximumEntries int) ([]LocalEntry, error) {
	fd, err := root.openPath(canonicalPath, unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), "local-source-directory")
	if file == nil {
		_ = unix.Close(fd)
		return nil, ErrLocalUnsafe
	}
	defer file.Close()
	entries, err := file.ReadDir(maximumEntries + 1)
	// os.File.ReadDir(n) reports io.EOF when it returns fewer than n entries,
	// including a legitimate empty source directory.
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("read local source directory: %w", err)
	}
	if len(entries) > maximumEntries {
		return nil, ErrTooLarge
	}
	result := make([]LocalEntry, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if err := validateLocalPath("/" + name); err != nil {
			return nil, ErrLocalUnsafe
		}
		childPath := joinLocalPath(canonicalPath, name)
		if err := validateLocalPath(childPath); err != nil {
			return nil, ErrLocalUnsafe
		}
		entryFD, err := root.openPath(childPath, unix.O_PATH|unix.O_NOFOLLOW)
		if err != nil {
			return nil, err
		}
		identity, identityErr := localIdentityForFD(entryFD)
		_ = unix.Close(entryFD)
		if identityErr != nil {
			return nil, identityErr
		}
		if isDirectory(identity) {
			result = append(result, identity.entry(childPath, name, true))
			continue
		}
		if !isRegular(identity) {
			return nil, ErrLocalUnsafe
		}
		result = append(result, identity.entry(childPath, name, false))
	}
	return result, nil
}

// listDirectories is the directory-only picker operation. It retains the
// exact descriptor confinement used for ingestion but deliberately does not
// expose file entries or obtain their metadata. Unsafe non-directory children
// are ignored rather than followed; an unsafe selected/current directory still
// fails closed in openPath before enumeration begins.
func (root *linuxRootHandle) listDirectories(canonicalPath string, maximumEntries int) ([]LocalEntry, error) {
	fd, err := root.openPath(canonicalPath, unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), "local-source-directory")
	if file == nil {
		_ = unix.Close(fd)
		return nil, ErrLocalUnsafe
	}
	defer file.Close()
	entries, err := file.ReadDir(maximumEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("read local source directory: %w", err)
	}
	if len(entries) > maximumEntries {
		return nil, ErrTooLarge
	}
	result := make([]LocalEntry, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if err := validateLocalPath("/" + name); err != nil {
			return nil, ErrLocalUnsafe
		}
		childPath := joinLocalPath(canonicalPath, name)
		if err := validateLocalPath(childPath); err != nil {
			return nil, ErrLocalUnsafe
		}
		entryFD, openErr := root.openPath(childPath, unix.O_PATH|unix.O_DIRECTORY)
		if openErr != nil {
			// Files, symlinks, mount crossings, and concurrent replacement are
			// not directories available to this picker. Do not use an error to
			// disclose which host-level condition caused the exclusion.
			continue
		}
		identity, identityErr := localIdentityForFD(entryFD)
		_ = unix.Close(entryFD)
		if identityErr != nil {
			return nil, identityErr
		}
		if !isDirectory(identity) {
			continue
		}
		result = append(result, LocalEntry{Path: childPath, Name: name, IsCollection: true})
	}
	return result, nil
}

// validateDirectory is the no-enumeration typed-path authority check. Its
// openat2 flags are exactly the local-root confinement boundary: a symlink,
// magic link, mount crossing, replacement, or non-directory cannot become a
// source root merely because a browser supplied its spelling.
func (root *linuxRootHandle) validateDirectory(canonicalPath string) (localDirectoryIdentity, error) {
	selected, identity, err := root.openDirectory(canonicalPath)
	if err != nil {
		return "", err
	}
	defer selected.close() //nolint:errcheck
	return identity, nil
}

// openDirectory retains a descriptor rooted at the selected descendant. The
// caller must close it after all descendant enumeration and hashing complete;
// reopening the string path after this point would permit a rename race to
// retarget a source scan.
func (root *linuxRootHandle) openDirectory(canonicalPath string) (localRootHandle, localDirectoryIdentity, error) {
	fd, err := root.openPath(canonicalPath, unix.O_PATH|unix.O_DIRECTORY)
	if err != nil {
		return nil, "", err
	}
	identity, err := localIdentityForFD(fd)
	if err != nil {
		_ = unix.Close(fd)
		return nil, "", err
	}
	if !isDirectory(identity) {
		_ = unix.Close(fd)
		return nil, "", ErrLocalUnsafe
	}
	directoryIdentity, err := identity.directoryIdentity()
	if err != nil {
		_ = unix.Close(fd)
		return nil, "", err
	}
	return &linuxRootHandle{fd: fd, identity: identity}, localDirectoryIdentity(directoryIdentity), nil
}

func (root *linuxRootHandle) open(canonicalPath string, expected LocalFilePin) (io.ReadCloser, LocalEntry, error) {
	pathFD, err := root.openPath(canonicalPath, unix.O_PATH|unix.O_NOFOLLOW)
	if err != nil {
		return nil, LocalEntry{}, err
	}
	identity, err := localIdentityForFD(pathFD)
	if err != nil {
		_ = unix.Close(pathFD)
		return nil, LocalEntry{}, err
	}
	if !isRegular(identity) {
		_ = unix.Close(pathFD)
		return nil, LocalEntry{}, ErrLocalUnsafe
	}
	name := filepath.Base(canonicalPath)
	entry := identity.entry(canonicalPath, name, false)
	if expected.ExternalID != "" {
		if expected.ExternalID != entry.ExternalID || expected.Size != entry.Size ||
			(expected.ETag != "" && expected.ETag != entry.ETag) {
			_ = unix.Close(pathFD)
			return nil, LocalEntry{}, ErrChanged
		}
	}
	// O_PATH cannot read, which is intentional: inspect the object before
	// reopening the exact descriptor target. This avoids opening a FIFO/device
	// merely to find out that it was not a regular source file.
	readFD, err := unix.Open("/proc/self/fd/"+strconv.Itoa(pathFD), unix.O_RDONLY|unix.O_CLOEXEC, 0)
	_ = unix.Close(pathFD)
	if err != nil {
		return nil, LocalEntry{}, localUnixError(err)
	}
	reopened, err := localIdentityForFD(readFD)
	if err != nil {
		_ = unix.Close(readFD)
		return nil, LocalEntry{}, err
	}
	if !isRegular(reopened) || !identity.sameVersion(reopened) {
		_ = unix.Close(readFD)
		return nil, LocalEntry{}, ErrChanged
	}
	return &pinnedLocalReadCloser{file: os.NewFile(uintptr(readFD), "local-source-file"), expected: reopened}, entry, nil
}

func (root *linuxRootHandle) openPath(canonicalPath string, flags int) (int, error) {
	if root == nil || root.fd < 0 {
		return -1, ErrNotFound
	}
	relative := strings.TrimPrefix(canonicalPath, "/")
	if relative == "" {
		relative = "."
	}
	fd, err := unix.Openat2(root.fd, relative, &unix.OpenHow{
		Flags: uint64(flags | unix.O_CLOEXEC | unix.O_NOFOLLOW),
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_MAGICLINKS |
			unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV,
	})
	if err != nil {
		return -1, localUnixError(err)
	}
	return fd, nil
}

func localIdentityForFD(fd int) (localIdentity, error) {
	var stat unix.Statx_t
	requiredMask := unix.STATX_TYPE | unix.STATX_MODE | unix.STATX_INO | unix.STATX_SIZE |
		unix.STATX_MTIME | unix.STATX_CTIME | unix.STATX_MNT_ID
	mask := requiredMask | unix.STATX_BTIME
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH|unix.AT_NO_AUTOMOUNT|unix.AT_STATX_FORCE_SYNC, mask, &stat); err != nil {
		return localIdentity{}, localUnixError(err)
	}
	if stat.Mask&uint32(requiredMask) != uint32(requiredMask) || stat.Ino == 0 || stat.Mnt_id == 0 {
		return localIdentity{}, ErrLocalUnsafe
	}
	identity := localIdentity{
		mode: stat.Mode, mountID: stat.Mnt_id, deviceMajor: stat.Dev_major, deviceMinor: stat.Dev_minor, inode: stat.Ino,
		size: int64(stat.Size), mtimeSec: stat.Mtime.Sec, mtimeNsec: stat.Mtime.Nsec,
		ctimeSec: stat.Ctime.Sec, ctimeNsec: stat.Ctime.Nsec,
	}
	if stat.Mask&unix.STATX_BTIME != 0 {
		identity.birthKnown = true
		identity.birthSec, identity.birthNsec = stat.Btime.Sec, stat.Btime.Nsec
	}
	return identity, nil
}

func isDirectory(identity localIdentity) bool {
	return identity.mode&unix.S_IFMT == unix.S_IFDIR
}

func isRegular(identity localIdentity) bool {
	return identity.mode&unix.S_IFMT == unix.S_IFREG
}

func (identity localIdentity) externalID() string {
	birth := "unknown"
	if identity.birthKnown {
		birth = strconv.FormatInt(identity.birthSec, 10) + "." + strconv.FormatUint(uint64(identity.birthNsec), 10)
	} else {
		// Some filesystems cannot report btime. Include ctime in the durable
		// identity in that conservative fallback: a rename remains stable, but
		// a potentially reused inode is never silently treated as the old file.
		birth = "ctime-" + strconv.FormatInt(identity.ctimeSec, 10) + "." +
			strconv.FormatUint(uint64(identity.ctimeNsec), 10)
	}
	// mount IDs are namespace-local and can change after reboot.  Use the
	// persistent device/inode identity for inventory IDs; retain mountID only
	// in sameVersion below to keep an openat2 descriptor on its original mount.
	return "local:" + strconv.FormatUint(uint64(identity.deviceMajor), 10) + ":" +
		strconv.FormatUint(uint64(identity.deviceMinor), 10) + ":" +
		strconv.FormatUint(identity.inode, 10) + ":" + birth
}

func (identity localIdentity) rootFingerprintPart() string {
	return identity.externalID()
}

// directoryIdentity deliberately excludes size, mtime and ctime: normal
// child additions mutate directory metadata but cannot change what an
// immutable selected directory means. A selected source requires btime: a
// device/inode pair alone can be reused after deletion and is not sufficient
// authority for an immutable descendant.
func (identity localIdentity) directoryIdentity() (string, error) {
	if !identity.birthKnown {
		return "", ErrLocalUnsafe
	}
	birth := strconv.FormatInt(identity.birthSec, 10) + "." + strconv.FormatUint(uint64(identity.birthNsec), 10)
	return "local-directory:" + strconv.FormatUint(uint64(identity.deviceMajor), 10) + ":" +
		strconv.FormatUint(uint64(identity.deviceMinor), 10) + ":" + strconv.FormatUint(identity.inode, 10) + ":" + birth, nil
}

func (identity localIdentity) etag() string {
	return `"local-` + identity.externalID() + ":" + strconv.FormatInt(identity.size, 10) + ":" +
		strconv.FormatInt(identity.mtimeSec, 10) + "." + strconv.FormatUint(uint64(identity.mtimeNsec), 10) + ":" +
		strconv.FormatInt(identity.ctimeSec, 10) + "." + strconv.FormatUint(uint64(identity.ctimeNsec), 10) + `"`
}

func (identity localIdentity) entry(path, name string, directory bool) LocalEntry {
	return LocalEntry{Path: path, Name: name, IsCollection: directory, ExternalID: identity.externalID(),
		ETag: identity.etag(), Size: identity.size, ModifiedUnix: identity.mtimeSec*1_000_000_000 + int64(identity.mtimeNsec)}
}

func (identity localIdentity) sameVersion(other localIdentity) bool {
	return identity.mountID == other.mountID && identity.deviceMajor == other.deviceMajor &&
		identity.deviceMinor == other.deviceMinor && identity.inode == other.inode &&
		identity.birthKnown == other.birthKnown && identity.birthSec == other.birthSec && identity.birthNsec == other.birthNsec &&
		identity.size == other.size && identity.mtimeSec == other.mtimeSec && identity.mtimeNsec == other.mtimeNsec &&
		identity.ctimeSec == other.ctimeSec && identity.ctimeNsec == other.ctimeNsec
}

type pinnedLocalReadCloser struct {
	file     *os.File
	expected localIdentity
	seenEOF  bool
	closed   bool
}

func (reader *pinnedLocalReadCloser) Read(buffer []byte) (int, error) {
	if reader == nil || reader.file == nil || reader.closed {
		return 0, os.ErrClosed
	}
	count, err := reader.file.Read(buffer)
	if errors.Is(err, io.EOF) {
		reader.seenEOF = true
		if checkErr := reader.validate(); checkErr != nil {
			return count, checkErr
		}
	}
	return count, err
}

// Seek is intentionally available only on the already-inspected regular file
// descriptor. It lets the HTTP adapter serve a validated byte range without
// reopening by name; Close still revalidates the descriptor's version pin.
func (reader *pinnedLocalReadCloser) Seek(offset int64, whence int) (int64, error) {
	if reader == nil || reader.file == nil || reader.closed {
		return 0, os.ErrClosed
	}
	return reader.file.Seek(offset, whence)
}

func (reader *pinnedLocalReadCloser) Close() error {
	if reader == nil || reader.closed {
		return nil
	}
	reader.closed = true
	validation := reader.validate()
	closeErr := reader.file.Close()
	return errors.Join(validation, closeErr)
}

func (reader *pinnedLocalReadCloser) validate() error {
	if reader == nil || reader.file == nil {
		return ErrChanged
	}
	identity, err := localIdentityForFD(int(reader.file.Fd()))
	if err != nil || !isRegular(identity) || !reader.expected.sameVersion(identity) {
		return ErrChanged
	}
	return nil
}

func localUnixError(err error) error {
	switch {
	case errors.Is(err, unix.ENOENT):
		return ErrNotFound
	case errors.Is(err, unix.ENOTDIR), errors.Is(err, unix.EXDEV), errors.Is(err, unix.ELOOP),
		errors.Is(err, unix.EACCES), errors.Is(err, unix.EPERM),
		errors.Is(err, unix.EAGAIN), errors.Is(err, unix.ESTALE):
		return ErrLocalUnsafe
	default:
		return fmt.Errorf("open local source safely: %w", err)
	}
}
