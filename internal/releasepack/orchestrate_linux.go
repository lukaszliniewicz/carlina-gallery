//go:build linux

package releasepack

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

const (
	maximumSnapshotEntries    = 10_000
	maximumSnapshotPathBytes  = 1024
	maximumSnapshotPathDepth  = 32
	maximumSnapshotFileBytes  = 512 << 20
	maximumSnapshotTotalBytes = 2 << 30
)

// createBuildWorkspace uses the same descriptor-relative ownership model as
// release staging. Its cleanup is limited to the recorded inode/name below a
// retained /tmp descriptor; it never calls path-based RemoveAll.
func createBuildWorkspace() (string, func(), error) {
	parent, _, err := openAbsoluteDirectory("/tmp")
	if err != nil {
		return "", nil, ErrInvalidInput
	}
	for range 16 {
		var randomBytes [12]byte
		if _, err := rand.Read(randomBytes[:]); err != nil {
			_ = unix.Close(parent)
			return "", nil, ErrInvalidInput
		}
		name := ".carlina-release-build-" + hex.EncodeToString(randomBytes[:])
		if err := unix.Mkdirat(parent, name, 0o700); err != nil {
			if errors.Is(err, unix.EEXIST) {
				continue
			}
			_ = unix.Close(parent)
			return "", nil, ErrInvalidInput
		}
		fd, _, err := openChildDirectory(parent, name)
		if err != nil || unix.Fchmod(fd, 0o700) != nil {
			if fd >= 0 {
				_ = unix.Close(fd)
			}
			_ = unix.Unlinkat(parent, name, unix.AT_REMOVEDIR)
			_ = unix.Close(parent)
			return "", nil, ErrInvalidInput
		}
		identity, err := identityForFD(fd)
		if err != nil || !identity.directory() || identity.mode != 0o700 {
			_ = unix.Close(fd)
			_ = unix.Unlinkat(parent, name, unix.AT_REMOVEDIR)
			_ = unix.Close(parent)
			return "", nil, ErrInvalidInput
		}
		_ = unix.Close(fd)
		cleanup := func() {
			_ = removeKnownStage(parent, name, identity)
			_ = unix.Close(parent)
		}
		return filepath.Join("/tmp", name), cleanup, nil
	}
	_ = unix.Close(parent)
	return "", nil, ErrInvalidInput
}

// snapshotHead materializes exact raw blobs from the validated HEAD tree into
// an empty private descriptor-rooted directory. It uses only ls-tree and
// cat-file plumbing: no archive attributes, checkout filters, smudge drivers,
// worktree files, or local metadata can affect the bytes written.
func snapshotHead(ctx context.Context, runner CommandRunner, tools toolchain, repository, workspace, revision string) (string, error) {
	streamRunner, ok := runner.(StreamRunner)
	if !ok {
		return "", ErrInvalidInput
	}
	workspaceFD, _, err := openAbsoluteDirectory(workspace)
	if err != nil {
		return "", ErrInvalidInput
	}
	defer unix.Close(workspaceFD) //nolint:errcheck
	stageName, stageFD, stageIdentity, err := createStage(workspaceFD, "head")
	if err != nil {
		return "", ErrInvalidInput
	}
	ready := false
	defer func() {
		if !ready {
			_ = unix.Close(stageFD)
			_ = removeKnownStage(workspaceFD, stageName, stageIdentity)
		}
	}()
	treeOutput, err := runner.Run(ctx, Command{
		Dir: repository, Env: cleanGitEnvironment(workspace), Path: tools.git,
		Args: gitArguments(repository, "ls-tree", "-r", "-z", "--full-tree", revision), Timeout: gitDeadline, OutputLimit: outputLimit,
	})
	if err != nil {
		return "", ErrCommand
	}
	entries, err := parseSnapshotTree(treeOutput)
	if err != nil {
		return "", ErrInvalidInput
	}
	objectInput := make([]byte, 0, len(entries)*41)
	for _, entry := range entries {
		objectInput = append(objectInput, entry.object...)
		objectInput = append(objectInput, '\n')
	}
	request := Command{
		Dir: repository, Env: cleanGitEnvironment(workspace), Path: tools.git,
		Args: gitArguments(repository, "cat-file", "--batch"), Stdin: objectInput, Timeout: gitDeadline, OutputLimit: outputLimit,
	}
	if err := streamRunner.RunStream(ctx, request, func(reader io.Reader) error {
		return extractSnapshotBlobs(ctx, stageFD, entries, reader)
	}); err != nil {
		return "", ErrCommand
	}
	after, identityErr := identityForFD(stageFD)
	syncErr := unix.Fsync(stageFD)
	closeErr := unix.Close(stageFD)
	stageFD = -1
	if identityErr != nil || !stageIdentity.sameObject(after) || syncErr != nil || closeErr != nil {
		return "", ErrInvalidInput
	}
	ready = true
	return filepath.Join(workspace, stageName), nil
}

type snapshotEntry struct {
	path   string
	object string
	mode   uint32
}

func parseSnapshotTree(contents []byte) ([]snapshotEntry, error) {
	if len(contents) == 0 || len(contents) > outputLimit {
		return nil, ErrInvalidInput
	}
	parts := strings.Split(string(contents), "\x00")
	if len(parts) < 2 || parts[len(parts)-1] != "" || len(parts)-1 > maximumSnapshotEntries {
		return nil, ErrInvalidInput
	}
	entries := make([]snapshotEntry, 0, len(parts)-1)
	seen := make(map[string]struct{}, len(parts)-1)
	for _, raw := range parts[:len(parts)-1] {
		tab := strings.IndexByte(raw, '\t')
		if tab <= 0 || tab == len(raw)-1 {
			return nil, ErrInvalidInput
		}
		fields := strings.Split(raw[:tab], " ")
		if len(fields) != 3 || fields[1] != "blob" || !revisionPattern.MatchString(fields[2]) {
			return nil, ErrInvalidInput
		}
		var mode uint32
		switch fields[0] {
		case "100644":
			mode = dataFileMode
		case "100755":
			mode = executableFileMode
		default:
			return nil, ErrInvalidInput
		}
		path, err := safeSnapshotPath(raw[tab+1:])
		if err != nil {
			return nil, err
		}
		if _, duplicate := seen[path]; duplicate {
			return nil, ErrInvalidInput
		}
		seen[path] = struct{}{}
		entries = append(entries, snapshotEntry{path: path, object: fields[2], mode: mode})
	}
	return entries, nil
}

func extractSnapshotBlobs(ctx context.Context, rootFD int, entries []snapshotEntry, source io.Reader) error {
	if ctx == nil || ctx.Err() != nil || rootFD < 0 || source == nil || len(entries) == 0 || len(entries) > maximumSnapshotEntries {
		return ErrInvalidInput
	}
	reader := bufio.NewReaderSize(source, 1024)
	directories := map[string]int{"": rootFD}
	created := make([]int, 0)
	defer func() {
		for _, fd := range created {
			_ = unix.Close(fd)
		}
	}()
	remaining := int64(maximumSnapshotTotalBytes)
	for _, entry := range entries {
		object, length, err := readBlobHeader(reader)
		if err != nil || object != entry.object || length > maximumSnapshotFileBytes || length > remaining {
			return ErrInvalidInput
		}
		parentFD, err := ensureSnapshotDirectory(rootFD, directories, &created, path.Dir(entry.path))
		if err != nil {
			return ErrInvalidInput
		}
		if err := extractSnapshotFile(ctx, parentFD, path.Base(entry.path), entry.mode, length, reader); err != nil {
			return ErrInvalidInput
		}
		if delimiter, err := reader.ReadByte(); err != nil || delimiter != '\n' {
			return ErrInvalidInput
		}
		remaining -= length
	}
	if extra, err := reader.ReadByte(); err != io.EOF || extra != 0 {
		return ErrInvalidInput
	}
	keys := make([]string, 0, len(directories))
	for name := range directories {
		if name != "" {
			keys = append(keys, name)
		}
	}
	sort.Slice(keys, func(first, second int) bool {
		return strings.Count(keys[first], "/") > strings.Count(keys[second], "/")
	})
	for _, name := range keys {
		if unix.Fsync(directories[name]) != nil {
			return ErrInvalidInput
		}
	}
	return nil
}

func readBlobHeader(reader *bufio.Reader) (string, int64, error) {
	line, err := reader.ReadSlice('\n')
	if err != nil || len(line) < 9 || len(line) > 256 || line[len(line)-1] != '\n' {
		return "", 0, ErrInvalidInput
	}
	fields := strings.Split(string(line[:len(line)-1]), " ")
	if len(fields) != 3 || !revisionPattern.MatchString(fields[0]) || fields[1] != "blob" {
		return "", 0, ErrInvalidInput
	}
	length, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil || length < 0 || fields[2] != strconv.FormatInt(length, 10) {
		return "", 0, ErrInvalidInput
	}
	return fields[0], length, nil
}

func safeSnapshotPath(value string) (string, error) {
	if value == "" || len(value) > maximumSnapshotPathBytes || !validPathText(value) || strings.HasPrefix(value, "/") {
		return "", ErrInvalidInput
	}
	if value == "" || value == "." || path.Clean(value) != value || strings.HasPrefix(value, "../") || value == ".." {
		return "", ErrInvalidInput
	}
	if value == ".git" || strings.HasPrefix(value, ".git/") || strings.Count(value, "/")+1 > maximumSnapshotPathDepth {
		return "", ErrInvalidInput
	}
	return value, nil
}

func ensureSnapshotDirectory(rootFD int, directories map[string]int, created *[]int, relative string) (int, error) {
	if relative == "." || relative == "" {
		return rootFD, nil
	}
	currentFD := rootFD
	currentPath := ""
	for _, component := range strings.Split(relative, "/") {
		if component == "" || component == "." || component == ".." {
			return -1, ErrInvalidInput
		}
		if currentPath == "" {
			currentPath = component
		} else {
			currentPath += "/" + component
		}
		if known, ok := directories[currentPath]; ok {
			currentFD = known
			continue
		}
		if err := unix.Mkdirat(currentFD, component, packageDirectoryMode); err != nil && !errors.Is(err, unix.EEXIST) {
			return -1, ErrInvalidInput
		}
		childFD, identity, err := openChildDirectory(currentFD, component)
		if err != nil || !identity.directory() || unix.Fchmod(childFD, packageDirectoryMode) != nil {
			if childFD >= 0 {
				_ = unix.Close(childFD)
			}
			return -1, ErrInvalidInput
		}
		directories[currentPath] = childFD
		*created = append(*created, childFD)
		currentFD = childFD
	}
	return currentFD, nil
}

func extractSnapshotFile(ctx context.Context, parentFD int, name string, mode uint32, length int64, reader io.Reader) error {
	fd, err := unix.Openat(parentFD, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, mode)
	if err != nil {
		return ErrInvalidInput
	}
	destination := os.NewFile(uintptr(fd), "carlina-release-head-file")
	if destination == nil {
		_ = unix.Close(fd)
		return ErrInvalidInput
	}
	copyErr := copyExactBlob(ctx, reader, destination, length)
	chmodErr := unix.Fchmod(fd, mode)
	syncErr := unix.Fsync(fd)
	closeErr := destination.Close()
	if copyErr != nil || syncErr != nil || chmodErr != nil || closeErr != nil {
		return ErrInvalidInput
	}
	return nil
}

func copyExactBlob(ctx context.Context, source io.Reader, destination io.Writer, length int64) error {
	if ctx == nil || ctx.Err() != nil || source == nil || destination == nil || length < 0 {
		return ErrInvalidInput
	}
	buffer := make([]byte, streamChunkBytes)
	for length > 0 {
		if ctx.Err() != nil {
			return ErrInvalidInput
		}
		limit := len(buffer)
		if int64(limit) > length {
			limit = int(length)
		}
		count, readErr := source.Read(buffer[:limit])
		if count > 0 {
			written, writeErr := destination.Write(buffer[:count])
			if writeErr != nil || written != count {
				return ErrInvalidInput
			}
			length -= int64(count)
		}
		if readErr != nil && !(readErr == io.EOF && length == 0) {
			return ErrInvalidInput
		}
		if count == 0 && length > 0 {
			return ErrInvalidInput
		}
	}
	return nil
}
