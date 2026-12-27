//go:build linux

package setupapply

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	authorityFileMode          = 0o600
	privateDirectoryMode       = 0o700
	configurationDirectoryMode = 0o755
	lockPollInterval           = 10 * time.Millisecond
)

type owner struct {
	uid int
	gid int
}

// parentContract is intentionally small and exact. Setup owns only a few
// authority parents; it is not a generic filesystem-permissions framework.
// The configuration directory is traversable so the later service-owned key
// files can live beside root-only authority without requiring service-group
// mutation before the immutable installation record exists.
type parentContract struct {
	owner owner
	mode  uint32
}

type applyConfig struct {
	installationPath string
	lockPath         string
	anchor           string
	owner            owner
	production       bool
	syncFile         func(int) error
	syncDirectory    func(int) error
	renameNoReplace  func(int, string, int, string) error
	now              func() time.Time
}

func applyProduction(ctx context.Context, input Input) (Result, error) {
	if os.Geteuid() != 0 {
		return Result{}, ErrUnavailable
	}
	return applyWithConfig(ctx, input, productionApplyConfig())
}

// productionApplyConfig is the fixed authority writer configuration shared by
// standalone Apply and the initial coordinator's already-lock-held authority
// stage. It does not add an alternate authority or lock surface.
func productionApplyConfig() applyConfig {
	return applyConfig{
		installationPath: installationAuthorityPath,
		lockPath:         setupLockPath,
		anchor:           "/",
		owner:            owner{},
		production:       true,
		syncFile:         unix.Fsync,
		syncDirectory:    unix.Fsync,
		renameNoReplace:  renameNoReplace,
		now:              time.Now,
	}
}

func applyWithConfig(ctx context.Context, input Input, config applyConfig) (Result, error) {
	if _, err := validateApplyInvocation(ctx, input, config); err != nil {
		return Result{}, err
	}
	lock, err := acquireLock(ctx, config)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = lock.Close() }()
	return applyWithConfigLocked(ctx, input, config)
}

// applyWithConfigLocked is the authority-only half of Apply. The caller must
// already hold the exact setup lock represented by config; it never acquires a
// nested lock. It repeats pure invocation validation so an internal
// coordinator cannot bypass the sealed-authority boundary.
func applyWithConfigLocked(ctx context.Context, input Input, config applyConfig) (Result, error) {
	targets, err := validateApplyInvocation(ctx, input, config)
	if err != nil {
		return Result{}, err
	}

	// Discover every durable conflict before creating an authority file. This
	// makes an input that conflicts with release/local state fail without first
	// leaving a new installation document behind.
	statuses := make(map[Stage]Status, len(targets))
	for _, item := range targets {
		if err := checkContext(ctx); err != nil {
			return Result{}, err
		}
		exists, err := inspectTarget(item, config)
		if err != nil {
			return Result{}, stageError(item.stage, err)
		}
		if exists {
			statuses[item.stage] = StatusUnchanged
		}
	}

	for _, item := range targets {
		if err := checkContext(ctx); err != nil {
			return Result{}, err
		}
		if statuses[item.stage] == StatusUnchanged {
			continue
		}
		if err := persistAbsentTarget(item, config); err != nil {
			return Result{}, stageError(item.stage, err)
		}
		statuses[item.stage] = StatusCreated
	}
	return Result{
		Installation: statuses[StageInstallation],
		ReleaseState: statuses[StageReleaseState],
		LocalRoots:   statuses[StageLocalRoots],
	}, nil
}

func validateApplyInvocation(ctx context.Context, input Input, config applyConfig) ([]target, error) {
	if ctx == nil || config.installationPath == "" || config.lockPath == "" || config.anchor == "" ||
		config.syncFile == nil || config.syncDirectory == nil || config.renameNoReplace == nil || config.now == nil {
		return nil, ErrInvalidInput
	}
	if config.production && (config.owner.uid != 0 || config.owner.gid != 0 || config.installationPath != installationAuthorityPath || config.lockPath != setupLockPath || config.anchor != "/") {
		return nil, ErrInvalidInput
	}
	targets, err := canonicalTargets(input, config.installationPath)
	if err != nil {
		return nil, err
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	return targets, nil
}

// stageError deliberately retains only a closed stage internally. Callers get
// one of the package's fixed errors, never filesystem details.
func stageError(_ Stage, err error) error {
	return normalizeError(err)
}

// normalizeError is a function value rather than a blanket string wrapper so
// errors.Is retains the typed status selected by the descriptor operation.
func normalizeError(err error) error {
	switch {
	case errors.Is(err, ErrInvalidInput), errors.Is(err, ErrConflict), errors.Is(err, ErrUnsafe),
		errors.Is(err, ErrLockUnavailable), errors.Is(err, ErrUnavailable), errors.Is(err, ErrUnsupported):
		return err
	default:
		return ErrUnavailable
	}
}

func checkContext(ctx context.Context) error {
	if ctx == nil || ctx.Err() != nil {
		return ErrLockUnavailable
	}
	return nil
}

func acquireLock(ctx context.Context, config applyConfig) (*os.File, error) {
	// The supported lock lives below a private root-owned runtime directory.
	// Creating that directory here avoids a predictable-name squatting boundary
	// in Ubuntu's shared sticky /run/lock directory.
	parent, name, err := openParent(config.lockPath, config, true, lockParentContract(config))
	if err != nil {
		return nil, normalizeError(err)
	}
	defer unix.Close(parent)
	fd, err := unix.Openat(parent, name, unix.O_RDWR|unix.O_CREAT|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, authorityFileMode)
	if err != nil {
		return nil, ErrUnsafe
	}
	file := os.NewFile(uintptr(fd), "carlina-setup-lock")
	if file == nil {
		_ = unix.Close(fd)
		return nil, ErrUnavailable
	}
	if err := checkLockMetadata(fd, config.owner); err != nil {
		_ = file.Close()
		return nil, err
	}
	for {
		if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err == nil {
			return file, nil
		} else if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
			_ = file.Close()
			return nil, ErrUnavailable
		}
		if ctx == nil || ctx.Err() != nil {
			_ = file.Close()
			return nil, ErrLockUnavailable
		}
		timer := time.NewTimer(lockPollInterval)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			_ = file.Close()
			return nil, ErrLockUnavailable
		case <-timer.C:
		}
	}
}

func checkLockMetadata(fd int, expected owner) error {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return ErrUnavailable
	}
	if nodeType(stat.Mode) != unix.S_IFREG || int(stat.Uid) != expected.uid || int(stat.Gid) != expected.gid || uint32(stat.Mode&0o7777) != authorityFileMode {
		return ErrUnsafe
	}
	return nil
}

func inspectTarget(item target, config applyConfig) (bool, error) {
	parent, name, err := openParent(item.path, config, false, targetParentContract(item, config))
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return false, nil
		}
		return false, err
	}
	defer unix.Close(parent)
	metadataFD, err := unix.Openat(parent, name, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return false, nil
		}
		return false, ErrUnsafe
	}
	var before unix.Stat_t
	if err := unix.Fstat(metadataFD, &before); err != nil {
		_ = unix.Close(metadataFD)
		return false, ErrUnavailable
	}
	if err := unix.Close(metadataFD); err != nil {
		return false, ErrUnavailable
	}
	if nodeType(before.Mode) != unix.S_IFREG {
		return false, ErrUnsafe
	}
	if int(before.Uid) != config.owner.uid || int(before.Gid) != config.owner.gid || uint32(before.Mode&0o7777) != authorityFileMode || before.Size != int64(len(item.bytes)) {
		return false, ErrConflict
	}
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return false, ErrConflict
	}
	defer unix.Close(fd)
	var opened unix.Stat_t
	if err := unix.Fstat(fd, &opened); err != nil || nodeType(opened.Mode) != unix.S_IFREG || !sameFileVersion(before, opened) {
		return false, ErrConflict
	}
	contents, err := readExactFD(fd, len(item.bytes))
	if err != nil || string(contents) != string(item.bytes) {
		return false, ErrConflict
	}
	var after unix.Stat_t
	if err := unix.Fstat(fd, &after); err != nil || !sameFileVersion(before, after) || !sameFileVersion(opened, after) {
		return false, ErrConflict
	}
	return true, nil
}

func persistAbsentTarget(item target, config applyConfig) error {
	contract := targetParentContract(item, config)
	parent, name, err := openParent(item.path, config, true, contract)
	if err != nil {
		return err
	}
	defer unix.Close(parent)
	if err := checkFinalDirectory(parent, contract); err != nil {
		return err
	}
	// Another process may have created the final name after the complete
	// preflight. A no-replace rename below is the final guard; this descriptor
	// inspection turns a pre-existing name into an explicit conflict now.
	if exists, err := finalNameExists(parent, name); err != nil {
		return err
	} else if exists {
		return ErrConflict
	}

	temporary, err := temporaryName(config.now)
	if err != nil {
		return ErrUnavailable
	}
	fd, err := unix.Openat(parent, temporary, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, authorityFileMode)
	if err != nil {
		return ErrUnavailable
	}
	file := os.NewFile(uintptr(fd), "carlina-setup-authority")
	if file == nil {
		_ = unix.Close(fd)
		return ErrUnavailable
	}
	committed := false
	defer func() {
		if !committed {
			_ = unix.Unlinkat(parent, temporary, 0)
		}
	}()
	if err := unix.Fchmod(fd, authorityFileMode); err != nil {
		_ = file.Close()
		return ErrUnavailable
	}
	if err := unix.Fchown(fd, config.owner.uid, config.owner.gid); err != nil {
		_ = file.Close()
		return ErrUnavailable
	}
	if err := writeAll(file, item.bytes); err != nil {
		_ = file.Close()
		return ErrUnavailable
	}
	if err := config.syncFile(fd); err != nil {
		_ = file.Close()
		return ErrUnavailable
	}
	if err := checkAuthorityFile(fd, int64(len(item.bytes)), config.owner); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return ErrUnavailable
	}
	if err := config.renameNoReplace(parent, temporary, parent, name); err != nil {
		if errors.Is(err, unix.EEXIST) || errors.Is(err, unix.ENOTEMPTY) {
			return ErrConflict
		}
		return ErrUnavailable
	}
	committed = true
	if err := config.syncDirectory(parent); err != nil {
		return ErrUnavailable
	}
	return nil
}

func finalNameExists(parent int, name string) (bool, error) {
	fd, err := unix.Openat(parent, name, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return false, nil
		}
		if errors.Is(err, unix.ELOOP) {
			return true, ErrUnsafe
		}
		return false, ErrUnavailable
	}
	defer unix.Close(fd)
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return false, ErrUnavailable
	}
	if nodeType(stat.Mode) != unix.S_IFREG {
		return true, ErrUnsafe
	}
	return true, nil
}

func temporaryName(now func() time.Time) (string, error) {
	var randomBytes [16]byte
	if _, err := rand.Read(randomBytes[:]); err != nil {
		return "", err
	}
	return ".carlina-authority-" + now().UTC().Format("20060102150405") + "-" + hex.EncodeToString(randomBytes[:]), nil
}

func renameNoReplace(oldDirectory int, oldName string, newDirectory int, newName string) error {
	return unix.Renameat2(oldDirectory, oldName, newDirectory, newName, unix.RENAME_NOREPLACE)
}

func targetParentContract(item target, config applyConfig) parentContract {
	// The two configuration authority files use the supported, root-owned
	// traversable directory. The mutable release state remains in private
	// recovery storage. Inputs are validated before this adapter is entered,
	// and the stage is a closed package value, so no arbitrary contract is
	// derived from a caller path.
	switch item.stage {
	case StageInstallation, StageLocalRoots:
		return parentContract{owner: config.owner, mode: configurationDirectoryMode}
	case StageReleaseState:
		return parentContract{owner: config.owner, mode: privateDirectoryMode}
	default:
		return parentContract{}
	}
}

func lockParentContract(config applyConfig) parentContract {
	return parentContract{owner: config.owner, mode: privateDirectoryMode}
}

func openParent(targetPath string, config applyConfig, create bool, finalContract parentContract) (int, string, error) {
	if finalContract.mode != privateDirectoryMode && finalContract.mode != configurationDirectoryMode {
		return -1, "", ErrInvalidInput
	}
	if !validPathWithinAnchor(targetPath, config.anchor) {
		return -1, "", ErrUnsafe
	}
	anchorFD, err := unix.Open(config.anchor, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return -1, "", ErrUnsafe
	}
	if err := checkAncestorDirectory(anchorFD, config.owner); err != nil {
		_ = unix.Close(anchorFD)
		return -1, "", err
	}
	relative := strings.TrimPrefix(targetPath, config.anchor)
	relative = strings.TrimPrefix(relative, "/")
	components := strings.Split(relative, "/")
	if len(components) == 0 || components[len(components)-1] == "" {
		_ = unix.Close(anchorFD)
		return -1, "", ErrUnsafe
	}
	current := anchorFD
	for index, component := range components[:len(components)-1] {
		directoryMode := uint32(privateDirectoryMode)
		if index == len(components)-2 {
			directoryMode = finalContract.mode
		}
		next, err := unix.Openat(current, component, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		created := false
		if err != nil && errors.Is(err, unix.ENOENT) && create {
			mkdirErr := unix.Mkdirat(current, component, directoryMode)
			if mkdirErr == nil {
				created = true
			} else if !errors.Is(mkdirErr, unix.EEXIST) {
				_ = unix.Close(current)
				return -1, "", ErrUnavailable
			}
			next, err = unix.Openat(current, component, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		}
		if err != nil {
			_ = unix.Close(current)
			if errors.Is(err, unix.ENOENT) {
				return -1, "", syscall.ENOENT
			}
			return -1, "", ErrUnsafe
		}
		if created {
			if err := unix.Fchown(next, config.owner.uid, config.owner.gid); err != nil {
				_ = unix.Close(current)
				_ = unix.Close(next)
				return -1, "", ErrUnavailable
			}
			if err := unix.Fchmod(next, directoryMode); err != nil {
				_ = unix.Close(current)
				_ = unix.Close(next)
				return -1, "", ErrUnavailable
			}
			// Persist both the new directory's metadata and its name in the
			// parent before a successful apply can depend on it.
			if err := config.syncDirectory(next); err != nil {
				_ = unix.Close(current)
				_ = unix.Close(next)
				return -1, "", ErrUnavailable
			}
			if err := config.syncDirectory(current); err != nil {
				_ = unix.Close(current)
				_ = unix.Close(next)
				return -1, "", ErrUnavailable
			}
		}
		_ = unix.Close(current)
		if err := checkAncestorDirectory(next, config.owner); err != nil {
			_ = unix.Close(next)
			return -1, "", err
		}
		current = next
	}
	if err := checkAncestorDirectory(current, config.owner); err != nil {
		_ = unix.Close(current)
		return -1, "", err
	}
	if err := checkFinalDirectory(current, finalContract); err != nil {
		_ = unix.Close(current)
		return -1, "", err
	}
	return current, components[len(components)-1], nil
}

func validPathWithinAnchor(targetPath, anchor string) bool {
	if targetPath == "" || anchor == "" || !filepath.IsAbs(targetPath) || !filepath.IsAbs(anchor) ||
		filepath.Clean(targetPath) != targetPath || filepath.Clean(anchor) != anchor || targetPath == anchor {
		return false
	}
	if anchor == "/" {
		return true
	}
	return strings.HasPrefix(targetPath, anchor+"/")
}

func checkAncestorDirectory(fd int, expected owner) error {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return ErrUnavailable
	}
	if nodeType(stat.Mode) != unix.S_IFDIR || int(stat.Uid) != expected.uid || int(stat.Gid) != expected.gid || uint32(stat.Mode&0o022) != 0 {
		return ErrUnsafe
	}
	return nil
}

func checkFinalDirectory(fd int, contract parentContract) error {
	if err := checkAncestorDirectory(fd, contract.owner); err != nil {
		return err
	}
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return ErrUnavailable
	}
	if uint32(stat.Mode&0o7777) != contract.mode {
		return ErrUnsafe
	}
	return nil
}

func checkAuthorityFile(fd int, size int64, expected owner) error {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return ErrUnavailable
	}
	if nodeType(stat.Mode) != unix.S_IFREG || int(stat.Uid) != expected.uid || int(stat.Gid) != expected.gid ||
		uint32(stat.Mode&0o7777) != authorityFileMode || stat.Size != size {
		return ErrUnavailable
	}
	return nil
}

func nodeType(mode uint32) uint32 { return mode & unix.S_IFMT }

func sameFileVersion(first, second unix.Stat_t) bool {
	return first.Dev == second.Dev && first.Ino == second.Ino && first.Mode == second.Mode &&
		first.Size == second.Size && first.Mtim == second.Mtim && first.Ctim == second.Ctim
}

func readExactFD(fd int, length int) ([]byte, error) {
	// The caller owns fd and closes it. Duplicate it so os.File.Close cannot
	// invalidate the descriptor later used for post-read identity checks.
	duplicate, err := unix.Dup(fd)
	if err != nil {
		return nil, ErrUnavailable
	}
	reader := os.NewFile(uintptr(duplicate), "carlina-setup-authority-read-copy")
	if reader == nil {
		_ = unix.Close(duplicate)
		return nil, ErrUnavailable
	}
	defer reader.Close() //nolint:errcheck
	contents := make([]byte, length)
	if _, err := io.ReadFull(reader, contents); err != nil {
		return nil, err
	}
	var trailing [1]byte
	if count, err := reader.Read(trailing[:]); err != io.EOF || count != 0 {
		return nil, ErrConflict
	}
	return contents, nil
}

func writeAll(file *os.File, contents []byte) error {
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
