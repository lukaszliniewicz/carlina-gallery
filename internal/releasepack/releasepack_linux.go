//go:build linux

package releasepack

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimecontract"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

const (
	packageDirectoryMode uint32 = 0o755
	dataFileMode         uint32 = 0o644
	executableFileMode   uint32 = 0o755
	signingKeyMode       uint32 = 0o600
	maximumSidecarBytes  int64  = 1 << 20
	streamChunkBytes            = 32 << 10
)

type requiredScript struct {
	name string
	mode uint32
}

var requiredScripts = [...]requiredScript{
	{name: "build-media-stack.sh", mode: executableFileMode},
	{name: "carlina-vips", mode: executableFileMode},
	{name: "carlina-vipsheader", mode: executableFileMode},
	{name: "libraw-capabilities.cpp", mode: dataFileMode},
	{name: "vipsheader-fields.c", mode: dataFileMode},
}

// nodeIdentity is the descriptor-pinned version fence for every package input,
// output directory, and self-verified file. ctime/mtime make a same-size
// write fail closed, while mount/device/inode prevent descriptor replacement.
type nodeIdentity struct {
	kind        uint16
	mode        uint32
	uid         uint32
	gid         uint32
	size        int64
	inode       uint64
	mountID     uint64
	deviceMajor uint32
	deviceMinor uint32
	mtimeSec    int64
	mtimeNsec   uint32
	ctimeSec    int64
	ctimeNsec   uint32
}

func (identity nodeIdentity) sameVersion(second nodeIdentity) bool {
	return identity.kind == second.kind && identity.mode == second.mode && identity.uid == second.uid && identity.gid == second.gid &&
		identity.size == second.size && identity.inode == second.inode && identity.mountID == second.mountID &&
		identity.deviceMajor == second.deviceMajor && identity.deviceMinor == second.deviceMinor &&
		identity.mtimeSec == second.mtimeSec && identity.mtimeNsec == second.mtimeNsec &&
		identity.ctimeSec == second.ctimeSec && identity.ctimeNsec == second.ctimeNsec
}

func (identity nodeIdentity) sameObject(second nodeIdentity) bool {
	return identity.kind == second.kind && identity.uid == second.uid && identity.gid == second.gid && identity.inode == second.inode &&
		identity.mountID == second.mountID && identity.deviceMajor == second.deviceMajor && identity.deviceMinor == second.deviceMinor
}

func identityForFD(fd int) (nodeIdentity, error) {
	var stat unix.Statx_t
	mask := unix.STATX_TYPE | unix.STATX_MODE | unix.STATX_UID | unix.STATX_GID | unix.STATX_INO | unix.STATX_SIZE |
		unix.STATX_MTIME | unix.STATX_CTIME | unix.STATX_MNT_ID
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH|unix.AT_NO_AUTOMOUNT|unix.AT_STATX_FORCE_SYNC, mask, &stat); err != nil || stat.Mask&uint32(mask) != uint32(mask) || stat.Ino == 0 || stat.Mnt_id == 0 {
		return nodeIdentity{}, ErrInvalidInput
	}
	return nodeIdentity{
		kind: stat.Mode & unix.S_IFMT, mode: uint32(stat.Mode & 0o7777), uid: stat.Uid, gid: stat.Gid, size: int64(stat.Size), inode: stat.Ino,
		mountID: stat.Mnt_id, deviceMajor: stat.Dev_major, deviceMinor: stat.Dev_minor,
		mtimeSec: stat.Mtime.Sec, mtimeNsec: stat.Mtime.Nsec, ctimeSec: stat.Ctime.Sec, ctimeNsec: stat.Ctime.Nsec,
	}, nil
}

func (identity nodeIdentity) directory() bool { return identity.kind == unix.S_IFDIR }
func (identity nodeIdentity) regular() bool   { return identity.kind == unix.S_IFREG }

func validAbsolutePath(value string) bool {
	return value != "" && validPathText(value) && filepath.IsAbs(value) && filepath.Clean(value) == value && value != "/"
}

func validRequestPaths(request Request) bool {
	for _, value := range []string{request.Output, request.Sources.Galleryd, request.Sources.WebBuild, request.Sources.ScriptsDir, request.Sources.KeyFile} {
		if !validAbsolutePath(value) {
			return false
		}
	}
	return filepath.Base(request.Output) != "." && filepath.Base(request.Output) != ".."
}

// openAbsoluteDirectory resolves every component beneath a retained root
// descriptor in one openat2 call. A lexical preflight is never the authority
// boundary: RESOLVE_NO_SYMLINKS/RESOLVE_BENEATH prohibit ancestor replacement.
func openAbsoluteDirectory(absolute string) (int, nodeIdentity, error) {
	if !filepath.IsAbs(absolute) || filepath.Clean(absolute) != absolute {
		return -1, nodeIdentity{}, ErrInvalidInput
	}
	anchor, err := unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, nodeIdentity{}, ErrInvalidInput
	}
	defer unix.Close(anchor) //nolint:errcheck
	relative := strings.TrimPrefix(absolute, "/")
	if relative == "" {
		relative = "."
	}
	fd, err := unix.Openat2(anchor, relative, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOFOLLOW,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_MAGICLINKS | unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return -1, nodeIdentity{}, ErrInvalidInput
	}
	identity, err := identityForFD(fd)
	if err != nil || !identity.directory() {
		_ = unix.Close(fd)
		return -1, nodeIdentity{}, ErrInvalidInput
	}
	return fd, identity, nil
}

func splitAbsoluteFile(absolute string) (string, string, error) {
	if !validAbsolutePath(absolute) {
		return "", "", ErrInvalidInput
	}
	parent, name := filepath.Dir(absolute), filepath.Base(absolute)
	if name == "" || name == "." || name == ".." || filepath.Join(parent, name) != absolute {
		return "", "", ErrInvalidInput
	}
	return parent, name, nil
}

func openChild(parent int, name string) (int, nodeIdentity, error) {
	if name == "" || name == "." || name == ".." || path.Base(name) != name {
		return -1, nodeIdentity{}, ErrInvalidInput
	}
	fd, err := unix.Openat(parent, name, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return -1, nodeIdentity{}, ErrInvalidInput
	}
	identity, err := identityForFD(fd)
	if err != nil {
		_ = unix.Close(fd)
		return -1, nodeIdentity{}, ErrInvalidInput
	}
	return fd, identity, nil
}

func openChildDirectory(parent int, name string) (int, nodeIdentity, error) {
	if name == "" || name == "." || name == ".." || path.Base(name) != name {
		return -1, nodeIdentity{}, ErrInvalidInput
	}
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return -1, nodeIdentity{}, ErrInvalidInput
	}
	identity, err := identityForFD(fd)
	if err != nil || !identity.directory() {
		_ = unix.Close(fd)
		return -1, nodeIdentity{}, ErrInvalidInput
	}
	return fd, identity, nil
}

func openInputFile(absolute string) (int, nodeIdentity, error) {
	parentPath, name, err := splitAbsoluteFile(absolute)
	if err != nil {
		return -1, nodeIdentity{}, err
	}
	parent, _, err := openAbsoluteDirectory(parentPath)
	if err != nil {
		return -1, nodeIdentity{}, err
	}
	defer unix.Close(parent) //nolint:errcheck
	fd, identity, err := openChild(parent, name)
	if err != nil || !identity.regular() {
		if fd >= 0 {
			_ = unix.Close(fd)
		}
		return -1, nodeIdentity{}, ErrInvalidInput
	}
	return fd, identity, nil
}

func openDescriptorReader(fd int) (*os.File, error) {
	readerFD, err := unix.Open("/proc/self/fd/"+strconv.Itoa(fd), unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, ErrInvalidInput
	}
	reader := os.NewFile(uintptr(readerFD), "carlina-release-pinned-reader")
	if reader == nil {
		_ = unix.Close(readerFD)
		return nil, ErrInvalidInput
	}
	return reader, nil
}

func readExact(ctx context.Context, reader io.Reader, expected int64, sink io.Writer) (int64, error) {
	if ctx == nil || ctx.Err() != nil || expected < 0 {
		return 0, ErrInvalidInput
	}
	buffer := make([]byte, streamChunkBytes)
	var total int64
	for total < expected {
		if ctx.Err() != nil {
			return total, ErrInvalidInput
		}
		limit := len(buffer)
		if remaining := expected - total; remaining < int64(limit) {
			limit = int(remaining)
		}
		read, readErr := reader.Read(buffer[:limit])
		if read > 0 {
			written, writeErr := sink.Write(buffer[:read])
			total += int64(written)
			if writeErr != nil || written != read {
				return total, ErrInvalidInput
			}
		}
		if readErr != nil && !(readErr == io.EOF && total == expected) {
			return total, ErrInvalidInput
		}
		if read == 0 {
			return total, ErrInvalidInput
		}
	}
	var extra [1]byte
	if count, err := reader.Read(extra[:]); count != 0 || err != io.EOF {
		return total, ErrInvalidInput
	}
	return total, nil
}

func readBounded(ctx context.Context, fd int, before nodeIdentity, maximum int64) ([]byte, error) {
	if !before.regular() || before.size < 0 || before.size > maximum {
		return nil, ErrInvalidInput
	}
	reader, err := openDescriptorReader(fd)
	if err != nil {
		return nil, err
	}
	contents := make([]byte, before.size)
	_, readErr := readExact(ctx, reader, before.size, &byteSliceWriter{contents: contents})
	closeErr := reader.Close()
	after, statErr := identityForFD(fd)
	if readErr != nil || closeErr != nil || statErr != nil || !before.sameVersion(after) {
		wipe(contents)
		return nil, ErrInvalidInput
	}
	return contents, nil
}

type byteSliceWriter struct {
	contents []byte
	offset   int
}

func (writer *byteSliceWriter) Write(value []byte) (int, error) {
	if writer == nil || len(value) > len(writer.contents)-writer.offset {
		return 0, io.ErrShortWrite
	}
	copy(writer.contents[writer.offset:], value)
	writer.offset += len(value)
	return len(value), nil
}

// stageWriter owns only descriptors created below one fresh stage root. It
// never resolves a stage path after creation and fsyncs directories from leaves
// to root before the no-replace rename.
type stageWriter struct {
	directories         []int
	beforeSourceRecheck func()
	fsync               func(int) error
}

func (writer *stageWriter) sync(fd int) error {
	if writer.fsync == nil {
		return unix.Fsync(fd)
	}
	return writer.fsync(fd)
}

func (writer *stageWriter) makeDirectory(parent int, name string) (int, error) {
	if err := unix.Mkdirat(parent, name, packageDirectoryMode); err != nil {
		return -1, ErrInvalidInput
	}
	fd, identity, err := openChildDirectory(parent, name)
	if err != nil || !identity.directory() || unix.Fchmod(fd, packageDirectoryMode) != nil {
		if fd >= 0 {
			_ = unix.Close(fd)
		}
		return -1, ErrInvalidInput
	}
	identity, err = identityForFD(fd)
	if err != nil || identity.mode != packageDirectoryMode {
		_ = unix.Close(fd)
		return -1, ErrInvalidInput
	}
	writer.directories = append(writer.directories, fd)
	return fd, nil
}

func (writer *stageWriter) writeBytes(ctx context.Context, parent int, name string, mode uint32, contents []byte) error {
	return writer.copyPinned(ctx, parent, name, mode, -1, nodeIdentity{size: int64(len(contents))}, func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(contents)), nil
	})
}

func (writer *stageWriter) copyFile(ctx context.Context, parent int, name string, mode uint32, sourceFD int, source nodeIdentity) (setup.ReleaseFileEntry, error) {
	if !source.regular() || source.size < 0 {
		return setup.ReleaseFileEntry{}, ErrInvalidInput
	}
	hash := sha256.New()
	err := writer.copyPinned(ctx, parent, name, mode, sourceFD, source, func() (io.ReadCloser, error) {
		return openDescriptorReader(sourceFD)
	}, hash)
	if err != nil {
		return setup.ReleaseFileEntry{}, err
	}
	return setup.ReleaseFileEntry{Path: name, Mode: mode, Length: source.size, SHA256: hex.EncodeToString(hash.Sum(nil))}, nil
}

func (writer *stageWriter) copyPinned(ctx context.Context, parent int, name string, mode uint32, sourceFD int, source nodeIdentity, openReader func() (io.ReadCloser, error), digests ...io.Writer) error {
	if ctx == nil || ctx.Err() != nil || name == "" || path.Base(name) != name || (mode != dataFileMode && mode != executableFileMode) {
		return ErrInvalidInput
	}
	if sourceFD >= 0 {
		before, err := identityForFD(sourceFD)
		if err != nil || !source.sameVersion(before) {
			return ErrInvalidInput
		}
	}
	fd, err := unix.Openat(parent, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, mode)
	if err != nil {
		return ErrInvalidInput
	}
	destination := os.NewFile(uintptr(fd), "carlina-release-stage-file")
	if destination == nil {
		_ = unix.Close(fd)
		return ErrInvalidInput
	}
	reader, err := openReader()
	if err != nil || unix.Fchmod(fd, mode) != nil {
		_ = destination.Close()
		if reader != nil {
			_ = reader.Close()
		}
		return ErrInvalidInput
	}
	outputs := []io.Writer{destination}
	outputs = append(outputs, digests...)
	_, copyErr := readExact(ctx, reader, source.size, io.MultiWriter(outputs...))
	readerCloseErr := reader.Close()
	syncErr := writer.sync(fd)
	destinationIdentity, statErr := identityForFD(fd)
	destinationCloseErr := destination.Close()
	if copyErr != nil || readerCloseErr != nil || syncErr != nil || statErr != nil || destinationCloseErr != nil ||
		!destinationIdentity.regular() || destinationIdentity.mode != mode || destinationIdentity.size != source.size {
		return ErrInvalidInput
	}
	if sourceFD >= 0 {
		if writer.beforeSourceRecheck != nil {
			writer.beforeSourceRecheck()
		}
		after, err := identityForFD(sourceFD)
		if err != nil || !source.sameVersion(after) {
			return ErrInvalidInput
		}
	}
	return nil
}

func (writer *stageWriter) syncAndClose() error {
	for index := len(writer.directories) - 1; index >= 0; index-- {
		if writer.sync(writer.directories[index]) != nil || unix.Close(writer.directories[index]) != nil {
			return ErrInvalidInput
		}
	}
	writer.directories = nil
	return nil
}

func (writer *stageWriter) close() {
	for _, fd := range writer.directories {
		_ = unix.Close(fd)
	}
	writer.directories = nil
}

func Package(ctx context.Context, request Request) (Result, error) {
	return packageWithOps(ctx, request, releasePackageOps{fsync: unix.Fsync})
}

type releasePackageOps struct {
	fsync                   func(int) error
	beforePublishParentSync func()
}

func packageWithOps(ctx context.Context, request Request, operations releasePackageOps) (Result, error) {
	if operations.fsync == nil {
		return Result{}, ErrInvalidInput
	}
	if ctx == nil || ctx.Err() != nil || !validRequestPaths(request) {
		return Result{}, ErrInvalidInput
	}
	latest, err := LatestSchemaVersion()
	if err != nil || ValidateSpec(request.Spec, latest) != nil {
		return Result{}, ErrInvalidInput
	}
	parentPath, outputName, err := splitAbsoluteFile(request.Output)
	if err != nil {
		return Result{}, ErrInvalidInput
	}
	parentFD, _, err := openAbsoluteDirectory(parentPath)
	if err != nil {
		return Result{}, ErrInvalidInput
	}
	defer unix.Close(parentFD) //nolint:errcheck
	privateKey, err := readSigningKey(request.Sources.KeyFile)
	if err != nil {
		return Result{}, err
	}
	defer wipe(privateKey)

	stageName, stageFD, stageIdentity, err := createStage(parentFD, outputName)
	if err != nil {
		return Result{}, ErrInvalidInput
	}
	published := false
	defer func() {
		if !published {
			_ = removeKnownStage(parentFD, stageName, stageIdentity)
		}
	}()
	writer := &stageWriter{directories: []int{stageFD}, fsync: operations.fsync}
	defer writer.close()
	entries, err := stagePayload(ctx, writer, stageFD, request.Sources)
	if err != nil {
		return Result{}, err
	}
	manifest, manifestBytes, signature, err := signManifest(request.Spec, entries, privateKey)
	if err != nil {
		return Result{}, err
	}
	if err := writer.writeBytes(ctx, stageFD, setup.ReleaseManifestFilename, dataFileMode, manifestBytes); err != nil {
		return Result{}, err
	}
	if err := writer.writeBytes(ctx, stageFD, setup.ReleaseManifestSignatureFilename, dataFileMode, signature); err != nil {
		return Result{}, err
	}
	if err := writer.syncAndClose(); err != nil {
		return Result{}, err
	}
	verifyFD, verifiedIdentity, err := openChild(parentFD, stageName)
	if err != nil || !stageIdentity.sameObject(verifiedIdentity) || !verifiedIdentity.directory() ||
		verifyBundleExactFD(ctx, verifyFD, request.Spec.KeyID, privateKey.Public().(ed25519.PublicKey), manifestBytes, signature) != nil {
		if verifyFD >= 0 {
			_ = unix.Close(verifyFD)
		}
		return Result{}, ErrVerification
	}
	if unix.Close(verifyFD) != nil {
		return Result{}, ErrInvalidInput
	}
	if err := unix.Renameat2(parentFD, stageName, parentFD, outputName, unix.RENAME_NOREPLACE); err != nil {
		if errors.Is(err, unix.EEXIST) || errors.Is(err, unix.ENOTEMPTY) {
			existingFD, identity, openErr := openChild(parentFD, outputName)
			if openErr == nil && identity.directory() && verifyBundleExactFD(ctx, existingFD, request.Spec.KeyID, privateKey.Public().(ed25519.PublicKey), manifestBytes, signature) == nil {
				if unix.Close(existingFD) != nil || operations.fsync(parentFD) != nil {
					return Result{}, ErrInvalidInput
				}
				digest, digestErr := setup.ReleaseManifestDigest(manifest)
				if digestErr != nil {
					return Result{}, ErrVerification
				}
				return Result{Revision: request.Spec.Revision, BundlePath: request.Output, ManifestSHA256: digest, FileCount: len(entries)}, nil
			}
			if existingFD >= 0 {
				_ = unix.Close(existingFD)
			}
			return Result{}, ErrOutputExists
		}
		return Result{}, ErrInvalidInput
	}
	published = true
	if operations.beforePublishParentSync != nil {
		operations.beforePublishParentSync()
	}
	if operations.fsync(parentFD) != nil {
		return Result{}, ErrInvalidInput
	}
	digest, err := setup.ReleaseManifestDigest(manifest)
	if err != nil {
		return Result{}, ErrVerification
	}
	return Result{Revision: request.Spec.Revision, BundlePath: request.Output, ManifestSHA256: digest, FileCount: len(entries)}, nil
}

func createStage(parent int, outputName string) (string, int, nodeIdentity, error) {
	for range 16 {
		var randomBytes [12]byte
		if _, err := rand.Read(randomBytes[:]); err != nil {
			return "", -1, nodeIdentity{}, ErrInvalidInput
		}
		name := "." + outputName + ".staging-" + hex.EncodeToString(randomBytes[:])
		if err := unix.Mkdirat(parent, name, packageDirectoryMode); err != nil {
			if errors.Is(err, unix.EEXIST) {
				continue
			}
			return "", -1, nodeIdentity{}, ErrInvalidInput
		}
		cleanupEmptyStage := func() {
			_ = unix.Unlinkat(parent, name, unix.AT_REMOVEDIR)
		}
		fd, identity, err := openChildDirectory(parent, name)
		if err != nil || !identity.directory() || unix.Fchmod(fd, packageDirectoryMode) != nil {
			if fd >= 0 {
				_ = unix.Close(fd)
			}
			cleanupEmptyStage()
			return "", -1, nodeIdentity{}, ErrInvalidInput
		}
		identity, err = identityForFD(fd)
		if err != nil || identity.mode != packageDirectoryMode {
			_ = unix.Close(fd)
			cleanupEmptyStage()
			return "", -1, nodeIdentity{}, ErrInvalidInput
		}
		return name, fd, identity, nil
	}
	return "", -1, nodeIdentity{}, ErrInvalidInput
}

func stagePayload(ctx context.Context, writer *stageWriter, stageFD int, sources Sources) ([]setup.ReleaseFileEntry, error) {
	galleryFD, galleryIdentity, err := openInputFile(sources.Galleryd)
	if err != nil {
		return nil, ErrInvalidInput
	}
	defer unix.Close(galleryFD) //nolint:errcheck
	gallery, err := writer.copyFile(ctx, stageFD, "galleryd", executableFileMode, galleryFD, galleryIdentity)
	if err != nil {
		return nil, err
	}
	noticeFD, noticeIdentity, err := openInputFile(sources.ThirdPartyNotice)
	if err != nil {
		return nil, ErrInvalidInput
	}
	defer unix.Close(noticeFD) //nolint:errcheck
	notice, err := writer.copyFile(ctx, stageFD, "THIRD_PARTY_NOTICES.txt", dataFileMode, noticeFD, noticeIdentity)
	if err != nil {
		return nil, err
	}
	webFD, webIdentity, err := openAbsoluteDirectory(sources.WebBuild)
	if err != nil {
		return nil, ErrInvalidInput
	}
	defer unix.Close(webFD) //nolint:errcheck
	webDestination, err := writer.makeDirectory(stageFD, "web")
	if err != nil {
		return nil, err
	}
	entries := []setup.ReleaseFileEntry{gallery, notice}
	if err := copyWebDirectory(ctx, writer, webFD, webIdentity, webDestination, "web", webIdentity.mountID, &entries); err != nil {
		return nil, err
	}
	scriptsFD, scriptsIdentity, err := openAbsoluteDirectory(sources.ScriptsDir)
	if err != nil {
		return nil, ErrInvalidInput
	}
	defer unix.Close(scriptsFD) //nolint:errcheck
	scriptsDestination, err := writer.makeDirectory(stageFD, "scripts")
	if err != nil {
		return nil, err
	}
	for _, script := range requiredScripts {
		sourceFD, identity, err := openChild(scriptsFD, script.name)
		if err != nil || !identity.regular() || identity.mountID != scriptsIdentity.mountID {
			if sourceFD >= 0 {
				_ = unix.Close(sourceFD)
			}
			return nil, ErrInvalidInput
		}
		entry, copyErr := writer.copyFile(ctx, scriptsDestination, script.name, script.mode, sourceFD, identity)
		_ = unix.Close(sourceFD)
		if copyErr != nil {
			return nil, copyErr
		}
		entry.Path = "scripts/" + script.name
		entries = append(entries, entry)
	}
	if after, err := identityForFD(scriptsFD); err != nil || !scriptsIdentity.sameVersion(after) {
		return nil, ErrInvalidInput
	}
	sort.Slice(entries, func(first, second int) bool { return entries[first].Path < entries[second].Path })
	return entries, nil
}

func copyWebDirectory(ctx context.Context, writer *stageWriter, sourceFD int, sourceIdentity nodeIdentity, destinationFD int, relative string, mountID uint64, entries *[]setup.ReleaseFileEntry) error {
	before, err := identityForFD(sourceFD)
	if err != nil || !sourceIdentity.sameVersion(before) || !before.directory() || before.mountID != mountID {
		return ErrInvalidInput
	}
	directoryEntries, err := readDirectoryEntries(sourceFD)
	if err != nil {
		return err
	}
	for _, directoryEntry := range directoryEntries {
		if ctx == nil || ctx.Err() != nil {
			return ErrInvalidInput
		}
		childFD, childIdentity, err := openChild(sourceFD, directoryEntry)
		if err != nil || childIdentity.mountID != mountID {
			if childFD >= 0 {
				_ = unix.Close(childFD)
			}
			return ErrInvalidInput
		}
		childRelative := relative + "/" + directoryEntry
		switch {
		case childIdentity.directory():
			destinationChild, makeErr := writer.makeDirectory(destinationFD, directoryEntry)
			if makeErr == nil {
				makeErr = copyWebDirectory(ctx, writer, childFD, childIdentity, destinationChild, childRelative, mountID, entries)
			}
			_ = unix.Close(childFD)
			if makeErr != nil {
				return makeErr
			}
		case childIdentity.regular():
			entry, copyErr := writer.copyFile(ctx, destinationFD, directoryEntry, dataFileMode, childFD, childIdentity)
			_ = unix.Close(childFD)
			if copyErr != nil {
				return copyErr
			}
			entry.Path = childRelative
			*entries = append(*entries, entry)
		default:
			_ = unix.Close(childFD)
			return ErrInvalidInput
		}
	}
	after, err := identityForFD(sourceFD)
	if err != nil || !before.sameVersion(after) {
		return ErrInvalidInput
	}
	return nil
}

func readDirectoryEntries(fd int) ([]string, error) {
	readerFD, err := unix.Openat(fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, ErrInvalidInput
	}
	directory := os.NewFile(uintptr(readerFD), "carlina-release-pinned-directory")
	if directory == nil {
		_ = unix.Close(readerFD)
		return nil, ErrInvalidInput
	}
	entries, readErr := directory.ReadDir(-1)
	closeErr := directory.Close()
	if readErr != nil || closeErr != nil {
		return nil, ErrInvalidInput
	}
	result := make([]string, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if name == "" || name == "." || name == ".." || path.Base(name) != name {
			return nil, ErrInvalidInput
		}
		result = append(result, name)
	}
	sort.Strings(result)
	return result, nil
}

func signManifest(spec Spec, entries []setup.ReleaseFileEntry, privateKey ed25519.PrivateKey) (setup.ReleaseManifest, []byte, []byte, error) {
	manifest, err := setup.SealReleaseManifest(setup.ReleaseManifest{
		Version: setup.ReleaseManifestVersion, KeyID: spec.KeyID, Revision: spec.Revision, SchemaMin: spec.SchemaMin, SchemaMax: spec.SchemaMax,
		MediaStackIdentity: runtimecontract.MediaStackIdentity, RuntimeContract: runtimecontract.ContractID, Files: entries,
	})
	if err != nil {
		return setup.ReleaseManifest{}, nil, nil, ErrInvalidInput
	}
	encoded, err := setup.MarshalReleaseManifest(manifest)
	if err != nil || int64(len(encoded)) > maximumSidecarBytes {
		return setup.ReleaseManifest{}, nil, nil, ErrInvalidInput
	}
	signature := ed25519.Sign(privateKey, encoded)
	if len(signature) != ed25519.SignatureSize {
		return setup.ReleaseManifest{}, nil, nil, ErrVerification
	}
	publicKey := privateKey.Public().(ed25519.PublicKey)
	if setup.VerifyReleaseManifest(manifest, signature, spec.KeyID, map[string]ed25519.PublicKey{spec.KeyID: publicKey}) != nil {
		return setup.ReleaseManifest{}, nil, nil, ErrVerification
	}
	return manifest, encoded, signature, nil
}

func readSigningKey(absolute string) (ed25519.PrivateKey, error) {
	fd, before, err := openInputFile(absolute)
	if err != nil || before.mode != signingKeyMode || (int(before.uid) != os.Geteuid() && before.uid != 0) || before.size != ed25519.PrivateKeySize {
		if fd >= 0 {
			_ = unix.Close(fd)
		}
		return nil, ErrSigningKey
	}
	defer unix.Close(fd) //nolint:errcheck
	contents, err := readBounded(context.Background(), fd, before, ed25519.PrivateKeySize)
	if err != nil || len(contents) != ed25519.PrivateKeySize {
		wipe(contents)
		return nil, ErrSigningKey
	}
	canonical := ed25519.NewKeyFromSeed(contents[:ed25519.SeedSize])
	if subtle.ConstantTimeCompare(contents, canonical) != 1 {
		wipe(canonical)
		wipe(contents)
		return nil, ErrSigningKey
	}
	wipe(canonical)
	return ed25519.PrivateKey(contents), nil
}

// VerifyBundle performs the Linux descriptor-pinned unpacked-bundle form of
// setup's parser, signature, and exact tree verification. Publication repeats
// its stronger root-owned release-root verification before installation.
func VerifyBundle(root, keyID string, publicKey ed25519.PublicKey) error {
	if !validAbsolutePath(root) || len(publicKey) != ed25519.PublicKeySize {
		return ErrVerification
	}
	fd, _, err := openAbsoluteDirectory(root)
	if err != nil {
		return ErrVerification
	}
	defer unix.Close(fd) //nolint:errcheck
	return verifyBundleFD(context.Background(), fd, keyID, publicKey)
}

func verifyBundleFD(ctx context.Context, rootFD int, keyID string, publicKey ed25519.PublicKey) error {
	return verifyBundleExactFD(ctx, rootFD, keyID, publicKey, nil, nil)
}

func verifyBundleExactFD(ctx context.Context, rootFD int, keyID string, publicKey ed25519.PublicKey, expectedManifest, expectedSignature []byte) error {
	rootIdentity, err := identityForFD(rootFD)
	if err != nil || !rootIdentity.directory() || rootIdentity.mode != packageDirectoryMode || len(publicKey) != ed25519.PublicKeySize {
		return ErrVerification
	}
	manifestBytes, err := readSidecar(ctx, rootFD, setup.ReleaseManifestFilename, nil)
	if err != nil {
		return ErrVerification
	}
	if expectedManifest != nil && subtle.ConstantTimeCompare(manifestBytes, expectedManifest) != 1 {
		return ErrVerification
	}
	signature, err := readSidecar(ctx, rootFD, setup.ReleaseManifestSignatureFilename, nil)
	if err != nil || len(signature) != ed25519.SignatureSize {
		return ErrVerification
	}
	if expectedSignature != nil && subtle.ConstantTimeCompare(signature, expectedSignature) != 1 {
		return ErrVerification
	}
	manifest, err := setup.ParseReleaseManifest(manifestBytes)
	if err != nil || setup.VerifyReleaseManifest(manifest, signature, keyID, map[string]ed25519.PublicKey{keyID: append(ed25519.PublicKey(nil), publicKey...)}) != nil {
		return ErrVerification
	}
	expectedFiles := make(map[string]setup.ReleaseFileEntry, len(manifest.Files))
	expectedDirectories := make(map[string]struct{})
	for _, entry := range manifest.Files {
		expectedFiles[entry.Path] = entry
		for directory := path.Dir(entry.Path); directory != "."; directory = path.Dir(directory) {
			expectedDirectories[directory] = struct{}{}
		}
	}
	seen := make(map[string]struct{}, len(expectedFiles))
	if err := verifyDirectory(ctx, rootFD, rootIdentity, "", rootIdentity.mountID, expectedFiles, expectedDirectories, seen, manifestBytes, signature); err != nil || len(seen) != len(expectedFiles) {
		return ErrVerification
	}
	return nil
}

func readSidecar(ctx context.Context, parent int, name string, expected []byte) ([]byte, error) {
	fd, before, err := openChild(parent, name)
	if err != nil || !before.regular() || before.mode != dataFileMode || before.size < 0 || before.size > maximumSidecarBytes {
		if fd >= 0 {
			_ = unix.Close(fd)
		}
		return nil, ErrVerification
	}
	defer unix.Close(fd) //nolint:errcheck
	contents, err := readBounded(ctx, fd, before, maximumSidecarBytes)
	if err != nil || (expected != nil && subtle.ConstantTimeCompare(contents, expected) != 1) {
		return nil, ErrVerification
	}
	return contents, nil
}

func verifyDirectory(ctx context.Context, fd int, before nodeIdentity, relative string, mountID uint64, expectedFiles map[string]setup.ReleaseFileEntry, expectedDirectories map[string]struct{}, seen map[string]struct{}, manifestBytes, signature []byte) error {
	if ctx == nil || ctx.Err() != nil || !before.directory() || before.mode != packageDirectoryMode || before.mountID != mountID {
		return ErrVerification
	}
	entries, err := readDirectoryEntries(fd)
	if err != nil {
		return ErrVerification
	}
	for _, name := range entries {
		childFD, identity, err := openChild(fd, name)
		if err != nil || identity.mountID != mountID {
			if childFD >= 0 {
				_ = unix.Close(childFD)
			}
			return ErrVerification
		}
		childRelative := name
		if relative != "" {
			childRelative = relative + "/" + name
		}
		var verifyErr error
		switch {
		case identity.directory():
			if _, ok := expectedDirectories[childRelative]; !ok {
				verifyErr = ErrVerification
			} else {
				verifyErr = verifyDirectory(ctx, childFD, identity, childRelative, mountID, expectedFiles, expectedDirectories, seen, manifestBytes, signature)
			}
		case identity.regular() && relative == "" && name == setup.ReleaseManifestFilename:
			_, verifyErr = readSidecar(ctx, fd, name, manifestBytes)
		case identity.regular() && relative == "" && name == setup.ReleaseManifestSignatureFilename:
			_, verifyErr = readSidecar(ctx, fd, name, signature)
		case identity.regular():
			expected, ok := expectedFiles[childRelative]
			if !ok {
				verifyErr = ErrVerification
			} else if _, duplicate := seen[childRelative]; duplicate {
				verifyErr = ErrVerification
			} else if verifyErr = verifyPayload(ctx, childFD, identity, expected); verifyErr == nil {
				seen[childRelative] = struct{}{}
			}
		default:
			verifyErr = ErrVerification
		}
		_ = unix.Close(childFD)
		if verifyErr != nil {
			return ErrVerification
		}
	}
	after, err := identityForFD(fd)
	if err != nil || !before.sameVersion(after) {
		return ErrVerification
	}
	return nil
}

func verifyPayload(ctx context.Context, fd int, before nodeIdentity, expected setup.ReleaseFileEntry) error {
	if !before.regular() || before.mode != expected.Mode || before.size != expected.Length || expected.Length < 0 {
		return ErrVerification
	}
	reader, err := openDescriptorReader(fd)
	if err != nil {
		return ErrVerification
	}
	hash := sha256.New()
	_, readErr := readExact(ctx, reader, expected.Length, hash)
	closeErr := reader.Close()
	after, statErr := identityForFD(fd)
	if readErr != nil || closeErr != nil || statErr != nil || !before.sameVersion(after) || hex.EncodeToString(hash.Sum(nil)) != expected.SHA256 {
		return ErrVerification
	}
	return nil
}

func removeKnownStage(parent int, name string, expected nodeIdentity) error {
	fd, identity, err := openChild(parent, name)
	if err != nil || !identity.directory() || !expected.sameObject(identity) {
		if fd >= 0 {
			_ = unix.Close(fd)
		}
		return ErrInvalidInput
	}
	defer unix.Close(fd) //nolint:errcheck
	if err := removeDirectoryContents(fd); err != nil {
		return err
	}
	if unix.Unlinkat(parent, name, unix.AT_REMOVEDIR) != nil {
		return ErrInvalidInput
	}
	return nil
}

func removeDirectoryContents(fd int) error {
	entries, err := readDirectoryEntries(fd)
	if err != nil {
		return err
	}
	for _, name := range entries {
		childFD, identity, err := openChild(fd, name)
		if err != nil {
			return err
		}
		if identity.directory() {
			err = removeDirectoryContents(childFD)
			_ = unix.Close(childFD)
			if err == nil {
				err = unix.Unlinkat(fd, name, unix.AT_REMOVEDIR)
			}
		} else {
			_ = unix.Close(childFD)
			err = unix.Unlinkat(fd, name, 0)
		}
		if err != nil {
			return ErrInvalidInput
		}
	}
	return nil
}

func wipe(value []byte) {
	for index := range value {
		value[index] = 0
	}
}
