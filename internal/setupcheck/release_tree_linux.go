//go:build linux

package setupcheck

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path"
	"sort"
	"strconv"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

const maxReleasePayloadBytes int64 = 1 << 40
const maxReleaseManifestBytes = 1 << 20

// verifyReleaseTree inventories the exact payload tree anchored by root. It
// accepts directories solely as containers, but no extra regular file, link,
// device, or mount may hide there. Failure is intentionally a boolean: Probe
// callers must not leak a file name or syscall diagnostic into a setup report.
func verifyReleaseTree(root string, manifestBytes, signature []byte, manifest setup.ReleaseManifest) bool {
	return verifyReleaseTreeContext(context.Background(), root, manifestBytes, signature, manifest)
}

// verifyReleaseTreeContext is the production release-tree verifier with a
// caller-owned deadline. It does no asynchronous work: cancellation is
// checked at each traversal/read boundary, so no goroutine survives a timeout.
func verifyReleaseTreeContext(ctx context.Context, root string, manifestBytes, signature []byte, manifest setup.ReleaseManifest) bool {
	return verifyReleaseTreeForOwnerWithAncestorSafetyContext(ctx, root, manifestBytes, signature, manifest, 0, 0, nil, true)
}

// verifyReleaseTreeForOwner is the private test seam for unprivileged
// temporary trees. The production probe always calls verifyReleaseTree, which
// fixes the release owner/group to root:root.
func verifyReleaseTreeForOwner(root string, manifestBytes, signature []byte, manifest setup.ReleaseManifest, expectedUID, expectedGID int, beforeRead func(string)) bool {
	return verifyReleaseTreeForOwnerWithAncestorSafetyContext(context.Background(), root, manifestBytes, signature, manifest, expectedUID, expectedGID, beforeRead, false)
}

// verifyReleaseTreeForOwnerWithAncestorSafety keeps the test seam explicit:
// production always requires a root-owned, non-shared ancestor chain, while
// unprivileged temporary test trees may deliberately exercise payload checks
// without claiming to model an installed location.
func verifyReleaseTreeForOwnerWithAncestorSafety(root string, manifestBytes, signature []byte, manifest setup.ReleaseManifest, expectedUID, expectedGID int, beforeRead func(string), requireSafeAncestors bool) bool {
	return verifyReleaseTreeForOwnerWithAncestorSafetyContext(context.Background(), root, manifestBytes, signature, manifest, expectedUID, expectedGID, beforeRead, requireSafeAncestors)
}

func verifyReleaseTreeForOwnerWithAncestorSafetyContext(ctx context.Context, root string, manifestBytes, signature []byte, manifest setup.ReleaseManifest, expectedUID, expectedGID int, beforeRead func(string), requireSafeAncestors bool) bool {
	if ctx == nil || ctx.Err() != nil {
		return false
	}
	if len(manifestBytes) == 0 || len(signature) != 64 || !manifestPayloadBounds(manifest) {
		return false
	}
	fd, _, ancestorsSafe, err := openNoFollow(root)
	if err != nil {
		return false
	}
	defer unix.Close(fd)
	if requireSafeAncestors && !ancestorsSafe {
		return false
	}
	rootInfo, err := treeIdentity(fd)
	if err != nil || !validReleaseDirectory(rootInfo, expectedUID, expectedGID) || !rootInfo.mountKnown {
		return false
	}
	expected := make(map[string]setup.ReleaseFileEntry, len(manifest.Files))
	expectedDirectories := make(map[string]bool, len(manifest.Files))
	for _, entry := range manifest.Files {
		if ctx.Err() != nil {
			return false
		}
		expected[entry.Path] = entry
		for directory := path.Dir(entry.Path); directory != "."; directory = path.Dir(directory) {
			expectedDirectories[directory] = true
		}
	}
	inventorySize := len(expected) + len(expectedDirectories) + 3 // Root and both envelope sidecars.
	inventory := make(map[string]treeFileIdentity, inventorySize)
	if !verifyTreeDirectory(ctx, fd, "", rootInfo.mountID, expected, expectedDirectories, inventory, manifestBytes, signature, expectedUID, expectedGID, beforeRead) || len(inventory) != inventorySize {
		return false
	}
	seen := make(map[string]bool, len(inventory))
	return verifyTreeInventory(ctx, fd, "", inventory, seen) && len(seen) == len(inventory) &&
		directoryContainsRequiredSidecars(ctx, fd, rootInfo.mountID, manifestBytes, signature, expectedUID, expectedGID)
}

func manifestPayloadBounds(manifest setup.ReleaseManifest) bool {
	if len(manifest.Files) == 0 || len(manifest.Files) > 100000 {
		return false
	}
	var total int64
	for _, entry := range manifest.Files {
		if entry.Length < 0 || entry.Length > maxReleasePayloadBytes || total > maxReleasePayloadBytes-entry.Length {
			return false
		}
		total += entry.Length
	}
	return true
}

func verifyTreeDirectory(ctx context.Context, fd int, relative string, mountID uint64, expected map[string]setup.ReleaseFileEntry, expectedDirectories map[string]bool, inventory map[string]treeFileIdentity, manifestBytes, signature []byte, expectedUID, expectedGID int, beforeRead func(string)) bool {
	if ctx == nil || ctx.Err() != nil {
		return false
	}
	before, err := treeIdentity(fd)
	_, duplicate := inventory[relative]
	if err != nil || duplicate || !validReleaseDirectory(before, expectedUID, expectedGID) || before.mountID != mountID {
		return false
	}
	inventory[relative] = before
	entries, ok := readTreeDirectory(ctx, fd)
	if !ok {
		return false
	}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return false
		}
		name := entry.Name()
		if name == "" || name == "." || name == ".." || path.Base(name) != name {
			return false
		}
		childRelative := name
		if relative != "" {
			childRelative = relative + "/" + name
		}
		if _, duplicate := inventory[childRelative]; duplicate {
			return false
		}
		childFD, err := unix.Openat(fd, name, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if err != nil {
			return false
		}
		identity, identityErr := treeIdentity(childFD)
		if identityErr != nil || identity.mountID != mountID {
			_ = unix.Close(childFD)
			return false
		}
		switch identity.kind {
		case NodeDirectory:
			if !expectedDirectories[childRelative] || !validReleaseDirectory(identity, expectedUID, expectedGID) || !verifyTreeDirectory(ctx, childFD, childRelative, mountID, expected, expectedDirectories, inventory, manifestBytes, signature, expectedUID, expectedGID, beforeRead) {
				_ = unix.Close(childFD)
				return false
			}
			_ = unix.Close(childFD)
		case NodeFile:
			if relative == "" && (name == setup.ReleaseManifestFilename || name == setup.ReleaseManifestSignatureFilename) {
				expectedBytes := manifestBytes
				if name == setup.ReleaseManifestSignatureFilename {
					expectedBytes = signature
				}
				if identity.mode != 0o644 || !matchesReleaseOwner(identity, expectedUID, expectedGID) || !readExactSidecar(ctx, childFD, identity, expectedBytes) {
					_ = unix.Close(childFD)
					return false
				}
				inventory[childRelative] = identity
				_ = unix.Close(childFD)
				continue
			}
			expectedEntry, found := expected[childRelative]
			if !found || !verifyPayloadFile(ctx, childFD, identity, expectedEntry, childRelative, expectedUID, expectedGID, beforeRead) {
				_ = unix.Close(childFD)
				return false
			}
			inventory[childRelative] = identity
			_ = unix.Close(childFD)
		default:
			_ = unix.Close(childFD)
			return false
		}
	}
	after, statErr := treeIdentity(fd)
	return ctx.Err() == nil && statErr == nil && sameTreeVersion(before, after)
}

// Re-enumerate the complete tree from the held root descriptor: directory
// metadata alone may miss an addition to a directory already visited above.
// This final observation checks identities, without reading payloads again.
func verifyTreeInventory(ctx context.Context, fd int, relative string, inventory map[string]treeFileIdentity, seen map[string]bool) bool {
	if ctx == nil || ctx.Err() != nil || seen[relative] {
		return false
	}
	before, err := treeIdentity(fd)
	expected, found := inventory[relative]
	if err != nil || !found || before.kind != NodeDirectory || !sameTreeVersion(expected, before) {
		return false
	}
	seen[relative] = true
	entries, ok := readTreeDirectory(ctx, fd)
	if !ok {
		return false
	}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return false
		}
		name := entry.Name()
		if name == "" || name == "." || name == ".." || path.Base(name) != name {
			return false
		}
		childRelative := name
		if relative != "" {
			childRelative = relative + "/" + name
		}
		expected, found := inventory[childRelative]
		if !found || seen[childRelative] {
			return false
		}
		childFD, err := unix.Openat(fd, name, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if err != nil {
			return false
		}
		identity, identityErr := treeIdentity(childFD)
		ok := identityErr == nil && sameTreeVersion(expected, identity)
		if ok && identity.kind == NodeDirectory {
			ok = verifyTreeInventory(ctx, childFD, childRelative, inventory, seen)
		} else if ok {
			seen[childRelative] = true
		}
		_ = unix.Close(childFD)
		if !ok {
			return false
		}
	}
	after, statErr := treeIdentity(fd)
	return ctx.Err() == nil && statErr == nil && sameTreeVersion(before, after)
}

func readTreeDirectory(ctx context.Context, fd int) ([]os.DirEntry, bool) {
	if ctx == nil || ctx.Err() != nil {
		return nil, false
	}
	readFD, err := unix.Openat(fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, false
	}
	directory := os.NewFile(uintptr(readFD), "release-tree-directory")
	if directory == nil {
		_ = unix.Close(readFD)
		return nil, false
	}
	entries, err := directory.ReadDir(-1)
	closeErr := directory.Close()
	if ctx.Err() != nil || err != nil || closeErr != nil {
		return nil, false
	}
	sort.Slice(entries, func(first, second int) bool { return entries[first].Name() < entries[second].Name() })
	return entries, true
}

func directoryContainsRequiredSidecars(ctx context.Context, fd int, mountID uint64, manifestBytes, signature []byte, expectedUID, expectedGID int) bool {
	for _, sidecar := range []struct {
		name string
		data []byte
	}{{setup.ReleaseManifestFilename, manifestBytes}, {setup.ReleaseManifestSignatureFilename, signature}} {
		childFD, err := unix.Openat(fd, sidecar.name, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if err != nil {
			return false
		}
		identity, identityErr := treeIdentity(childFD)
		ok := ctx != nil && ctx.Err() == nil && identityErr == nil && identity.mountID == mountID && identity.kind == NodeFile && identity.mode == 0o644 && matchesReleaseOwner(identity, expectedUID, expectedGID) && readExactSidecar(ctx, childFD, identity, sidecar.data)
		_ = unix.Close(childFD)
		if !ok {
			return false
		}
	}
	return true
}

type treeFileIdentity struct {
	kind       NodeKind
	mode       uint32
	uid        int
	gid        int
	size       int64
	inode      uint64
	mtimeSec   int64
	mtimeNsec  int64
	ctimeSec   int64
	ctimeNsec  int64
	mountID    uint64
	mountKnown bool
}

func treeIdentity(fd int) (treeFileIdentity, error) {
	var stat unix.Statx_t
	mask := unix.STATX_TYPE | unix.STATX_MODE | unix.STATX_INO | unix.STATX_SIZE | unix.STATX_MTIME | unix.STATX_CTIME | unix.STATX_MNT_ID
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH|unix.AT_NO_AUTOMOUNT|unix.AT_STATX_FORCE_SYNC, mask, &stat); err != nil {
		return treeFileIdentity{}, err
	}
	maskBits := uint32(mask)
	if stat.Mask&maskBits != maskBits || stat.Ino == 0 || stat.Mnt_id == 0 {
		return treeFileIdentity{}, unix.EIO
	}
	return treeFileIdentity{
		kind: nodeKind(uint32(stat.Mode)), mode: uint32(stat.Mode & 0o7777), uid: int(stat.Uid), gid: int(stat.Gid), size: int64(stat.Size), inode: stat.Ino,
		mtimeSec: stat.Mtime.Sec, mtimeNsec: int64(stat.Mtime.Nsec), ctimeSec: stat.Ctime.Sec, ctimeNsec: int64(stat.Ctime.Nsec),
		mountID: stat.Mnt_id, mountKnown: true,
	}, nil
}

func readExactSidecar(ctx context.Context, fd int, before treeFileIdentity, expected []byte) bool {
	if before.size != int64(len(expected)) || before.inode == 0 || len(expected) > maxReleaseManifestBytes {
		return false
	}
	readFD, err := openReadDescriptor(fd)
	if err != nil {
		return false
	}
	file := os.NewFile(uintptr(readFD), "release-sidecar")
	if file == nil {
		_ = unix.Close(readFD)
		return false
	}
	contents, err := readReleaseBytes(ctx, file, int64(len(expected))+1)
	closeErr := file.Close()
	after, statErr := treeIdentity(fd)
	return err == nil && closeErr == nil && statErr == nil && sameTreeVersion(before, after) && bytes.Equal(contents, expected)
}

func verifyPayloadFile(ctx context.Context, fd int, before treeFileIdentity, expected setup.ReleaseFileEntry, relative string, expectedUID, expectedGID int, beforeRead func(string)) bool {
	if before.kind != NodeFile || before.mode != expected.Mode || !matchesReleaseOwner(before, expectedUID, expectedGID) || before.size != expected.Length || before.inode == 0 {
		return false
	}
	if beforeRead != nil {
		beforeRead(relative)
	}
	if ctx == nil || ctx.Err() != nil {
		return false
	}
	readFD, err := openReadDescriptor(fd)
	if err != nil {
		return false
	}
	file := os.NewFile(uintptr(readFD), "release-payload")
	if file == nil {
		_ = unix.Close(readFD)
		return false
	}
	hash := sha256.New()
	bytesRead, copyErr := copyReleaseHash(ctx, hash, file, expected.Length+1)
	closeErr := file.Close()
	after, statErr := treeIdentity(fd)
	return copyErr == nil && closeErr == nil && statErr == nil && bytesRead == expected.Length &&
		sameTreeVersion(before, after) && bytes.Equal(hash.Sum(nil), decodeHexSHA256(expected.SHA256))
}

const releaseReadChunkBytes = 32 << 10

func readReleaseBytes(ctx context.Context, reader io.Reader, limit int64) ([]byte, error) {
	if limit < 0 {
		return nil, errors.New("invalid release read limit")
	}
	contents := bytes.NewBuffer(make([]byte, 0, min(limit, int64(releaseReadChunkBytes))))
	_, err := copyReleaseData(ctx, contents, reader, limit)
	return contents.Bytes(), err
}

func copyReleaseHash(ctx context.Context, hash io.Writer, reader io.Reader, limit int64) (int64, error) {
	return copyReleaseData(ctx, hash, reader, limit)
}

func copyReleaseData(ctx context.Context, destination io.Writer, reader io.Reader, limit int64) (int64, error) {
	if ctx == nil || ctx.Err() != nil || limit < 0 {
		return 0, context.Canceled
	}
	buffer := make([]byte, releaseReadChunkBytes)
	var total int64
	for {
		if ctx.Err() != nil {
			return total, ctx.Err()
		}
		readSize := len(buffer)
		if remaining := limit - total; remaining < int64(readSize) {
			readSize = int(remaining)
		}
		if readSize == 0 {
			return total, nil
		}
		read, readErr := reader.Read(buffer[:readSize])
		if read > 0 {
			written, writeErr := destination.Write(buffer[:read])
			total += int64(written)
			if writeErr != nil {
				return total, writeErr
			}
			if written != read {
				return total, io.ErrShortWrite
			}
		}
		if readErr == io.EOF {
			return total, nil
		}
		if readErr != nil {
			return total, readErr
		}
		if read == 0 {
			return total, io.ErrNoProgress
		}
	}
}

func sameTreeVersion(first, second treeFileIdentity) bool {
	return first.kind == second.kind && first.mode == second.mode && first.uid == second.uid && first.gid == second.gid && first.size == second.size && first.inode == second.inode &&
		first.mountID == second.mountID && first.mtimeSec == second.mtimeSec && first.mtimeNsec == second.mtimeNsec &&
		first.ctimeSec == second.ctimeSec && first.ctimeNsec == second.ctimeNsec
}

func validReleaseDirectory(identity treeFileIdentity, expectedUID, expectedGID int) bool {
	return identity.kind == NodeDirectory && identity.mode == 0o755 && matchesReleaseOwner(identity, expectedUID, expectedGID)
}

func matchesReleaseOwner(identity treeFileIdentity, expectedUID, expectedGID int) bool {
	return identity.uid == expectedUID && identity.gid == expectedGID
}

func decodeHexSHA256(value string) []byte {
	if len(value) != 64 {
		return nil
	}
	result := make([]byte, 32)
	for index := range result {
		upper, lower := value[index*2], value[index*2+1]
		first, firstOK := hexNibble(upper)
		second, secondOK := hexNibble(lower)
		if !firstOK || !secondOK {
			return nil
		}
		result[index] = first<<4 | second
	}
	return result
}

func hexNibble(value byte) (byte, bool) {
	switch {
	case value >= '0' && value <= '9':
		return value - '0', true
	case value >= 'a' && value <= 'f':
		return value - 'a' + 10, true
	default:
		return 0, false
	}
}

// O_PATH descriptors are intentionally used while walking the tree so a
// substituted FIFO/device is never opened for reading. Linux cannot open a
// regular O_PATH descriptor with openat(fd, "."); /proc/self/fd retains the
// already inspected object and is immediately compared again below.
func openReadDescriptor(fd int) (int, error) {
	return unix.Open("/proc/self/fd/"+strconv.Itoa(fd), unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
}
