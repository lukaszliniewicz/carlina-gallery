//go:build linux

package setupapply

import (
	"context"
	"errors"
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimecontract"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

const (
	runtimeEnvironmentMode            = 0o600
	runtimeUnitMode                   = 0o644
	maximumRuntimeArtifactBytes int64 = 128 << 10
)

type runtimeArtifact struct {
	path     string
	parent   string
	name     string
	bytes    []byte
	mode     uint32
	position int
}

type runtimeFilesConfig struct {
	requireRoot     bool
	isRoot          func() bool
	anchor          string
	root            owner
	production      bool
	acquireLock     func(context.Context) (*os.File, error)
	write           func(*os.File, []byte) error
	syncFile        func(int) error
	syncDirectory   func(int) error
	renameNoReplace func(int, string, int, string) error
	renameReplace   func(int, string, int, string) error
	temporaryName   func() (string, error)
}

func convergeRuntimeFiles(ctx context.Context, plan InitialPlan) (RuntimeFilesResult, error) {
	return convergeRuntimeFilesWithConfig(ctx, plan, productionRuntimeFilesConfig())
}

// productionRuntimeFilesConfig is the one fixed runtime-file configuration
// used by the standalone wrapper and, through its lock-held body, the initial
// coordinator. Its lock callback is validated but not acquired by the locked
// coordinator path.
func productionRuntimeFilesConfig() runtimeFilesConfig {
	return runtimeFilesConfig{
		requireRoot:     true,
		isRoot:          func() bool { return os.Geteuid() == 0 },
		anchor:          "/",
		root:            owner{},
		production:      true,
		acquireLock:     acquireRuntimeFilesLock,
		write:           writeAll,
		syncFile:        unix.Fsync,
		syncDirectory:   unix.Fsync,
		renameNoReplace: renameNoReplace,
		renameReplace:   unix.Renameat,
		temporaryName:   func() (string, error) { return temporaryName(time.Now) },
	}
}

func acquireRuntimeFilesLock(ctx context.Context) (*os.File, error) {
	return acquireLock(ctx, applyConfig{
		lockPath:      setupLockPath,
		anchor:        "/",
		owner:         owner{},
		syncDirectory: unix.Fsync,
	})
}

func convergeRuntimeFilesWithConfig(ctx context.Context, plan InitialPlan, config runtimeFilesConfig) (RuntimeFilesResult, error) {
	if err := validateRuntimeFilesInvocation(ctx, plan, config); err != nil {
		return RuntimeFilesResult{}, err
	}
	lock, err := config.acquireLock(ctx)
	if err != nil || lock == nil {
		return RuntimeFilesResult{}, ErrLockUnavailable
	}
	defer lock.Close() //nolint:errcheck
	// Runtime convergence overlaps the migration's stopped-service and
	// rollback topology.  Only the migration's private rendered-file writer
	// may run while its sealed marker is nonterminal.
	if err := rejectIncompleteMediaStackUpgradeIfPresentLocked(plan, releasePublisherConfig{anchor: config.anchor, root: config.root}); err != nil {
		return RuntimeFilesResult{}, err
	}
	return convergeRuntimeFilesLocked(ctx, plan, config)
}

// convergeRuntimeFilesLocked renders and persists the fixed runtime artifacts
// while its caller holds the common setup lock. It never acquires a lock of its
// own and repeats invocation validation before it touches an artifact.
func convergeRuntimeFilesLocked(ctx context.Context, plan InitialPlan, config runtimeFilesConfig) (RuntimeFilesResult, error) {
	if err := validateRuntimeFilesInvocation(ctx, plan, config); err != nil {
		return RuntimeFilesResult{}, err
	}
	rendered, err := RenderRuntimeFiles(plan)
	if err != nil {
		return RuntimeFilesResult{}, err
	}
	return convergeRenderedRuntimeFilesLocked(ctx, plan, rendered, config)
}

// convergeRenderedRuntimeFilesLocked is the one lock-held durable writer for
// runtime bytes. The normal caller renders the current contract above. The
// private media-stack migration is the only other caller: it renders the
// exact sealed predecessor bytes during a proved rollback, rather than ever
// guessing or preserving arbitrary files from disk.
func convergeRenderedRuntimeFilesLocked(ctx context.Context, plan InitialPlan, rendered RuntimeFiles, config runtimeFilesConfig) (RuntimeFilesResult, error) {
	if err := validateRuntimeFilesInvocation(ctx, plan, config); err != nil {
		return RuntimeFilesResult{}, err
	}
	artifacts, err := runtimeArtifacts(plan, rendered)
	if err != nil {
		return RuntimeFilesResult{}, err
	}

	states := make([]RuntimeStatus, len(artifacts))
	for index, artifact := range artifacts {
		if err := checkConvergeContext(ctx); err != nil {
			return RuntimeFilesResult{}, err
		}
		parent, err := openRuntimeParent(artifact, config)
		if err != nil {
			return RuntimeFilesResult{}, err
		}
		state, inspectErr := inspectRuntimeArtifact(parent, artifact, config.root)
		closeErr := unix.Close(parent)
		if inspectErr != nil {
			return RuntimeFilesResult{}, inspectErr
		}
		if closeErr != nil {
			return RuntimeFilesResult{}, ErrUnavailable
		}
		states[index] = state
	}

	for index, artifact := range artifacts {
		if err := checkConvergeContext(ctx); err != nil {
			return RuntimeFilesResult{}, err
		}
		parent, err := openRuntimeParent(artifact, config)
		if err != nil {
			return RuntimeFilesResult{}, err
		}
		state := states[index]
		if state == RuntimeStatusUnchanged {
			err = resyncRuntimeArtifact(parent, artifact, config.root, config)
		} else {
			state, err = persistRuntimeArtifact(ctx, parent, artifact, state, config)
		}
		closeErr := unix.Close(parent)
		if err != nil {
			return RuntimeFilesResult{}, err
		}
		if closeErr != nil {
			return RuntimeFilesResult{}, ErrUnavailable
		}
		states[index] = state
	}
	return runtimeResult(states), nil
}

func validateRuntimeFilesInvocation(ctx context.Context, plan InitialPlan, config runtimeFilesConfig) error {
	if err := validateInitialPlan(plan); err != nil {
		return err
	}
	if ctx == nil || ctx.Err() != nil || config.isRoot == nil || config.anchor == "" || config.acquireLock == nil || config.write == nil ||
		config.syncFile == nil || config.syncDirectory == nil || config.renameNoReplace == nil || config.renameReplace == nil || config.temporaryName == nil {
		return ErrUnavailable
	}
	if config.requireRoot && !config.isRoot() {
		return ErrUnavailable
	}
	if config.production && (config.anchor != "/" || config.root != (owner{}) ||
		plan.Authority.Installation.EnvironmentFile != initialEnvironmentFile || plan.Authority.Installation.UnitDirectory != initialUnitDirectory) {
		return ErrInvalidInput
	}
	if err := checkConvergeContext(ctx); err != nil {
		return err
	}
	rendered, err := RenderRuntimeFiles(plan)
	if err != nil {
		return err
	}
	if _, err := runtimeArtifacts(plan, rendered); err != nil {
		return err
	}
	return nil
}

func runtimeArtifacts(plan InitialPlan, rendered RuntimeFiles) ([]runtimeArtifact, error) {
	document := plan.Authority.Installation
	runtimeUnitNames, namesErr := runtimecontract.UnitNamesFor(document)
	if namesErr != nil {
		return nil, ErrInvalidInput
	}
	if len(rendered.Units) != len(runtimeUnitNames) || filepath.Base(document.EnvironmentFile) != runtimeEnvironmentName {
		return nil, ErrInvalidInput
	}
	artifacts := make([]runtimeArtifact, 0, len(rendered.Units)+1)
	artifacts = append(artifacts, runtimeArtifact{
		path: document.EnvironmentFile, parent: filepath.Dir(document.EnvironmentFile), name: runtimeEnvironmentName,
		bytes: append([]byte(nil), rendered.Environment...), mode: runtimeEnvironmentMode, position: 0,
	})
	for index, unit := range rendered.Units {
		if unit.Name != runtimeUnitNames[index] || filepath.Base(unit.Name) != unit.Name {
			return nil, ErrInvalidInput
		}
		path := filepath.Join(document.UnitDirectory, unit.Name)
		if filepath.Dir(path) != document.UnitDirectory {
			return nil, ErrInvalidInput
		}
		artifacts = append(artifacts, runtimeArtifact{path: path, parent: document.UnitDirectory, name: unit.Name,
			bytes: append([]byte(nil), unit.Contents...), mode: runtimeUnitMode, position: index + 1})
	}
	return artifacts, nil
}

func openRuntimeParent(artifact runtimeArtifact, config runtimeFilesConfig) (int, error) {
	if artifact.path == "" || artifact.parent == "" || filepath.Dir(artifact.path) != artifact.parent || filepath.Base(artifact.path) != artifact.name ||
		!validPathWithinAnchor(artifact.path, config.anchor) {
		return -1, ErrUnsafe
	}
	parent, _, err := openParent(artifact.path, applyConfig{
		anchor: config.anchor, owner: config.root, syncDirectory: config.syncDirectory,
	}, false, parentContract{owner: config.root, mode: configurationDirectoryMode})
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return -1, ErrUnsafe
		}
		return -1, err
	}
	return parent, nil
}

func inspectRuntimeArtifact(parent int, artifact runtimeArtifact, expected owner) (RuntimeStatus, error) {
	fd, err := unix.Openat(parent, artifact.name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return RuntimeStatusCreated, nil
		}
		return "", ErrUnsafe
	}
	defer unix.Close(fd) //nolint:errcheck
	var before unix.Stat_t
	if err := unix.Fstat(fd, &before); err != nil {
		return "", ErrUnavailable
	}
	if err := checkRuntimeArtifactMetadata(before, artifact, expected); err != nil {
		return "", err
	}
	if before.Size > maximumRuntimeArtifactBytes {
		return "", ErrConflict
	}
	contents, err := readExactFD(fd, int(before.Size))
	if err != nil {
		return "", ErrConflict
	}
	var after unix.Stat_t
	if err := unix.Fstat(fd, &after); err != nil || !sameFileVersion(before, after) {
		return "", ErrConflict
	}
	if string(contents) == string(artifact.bytes) {
		return RuntimeStatusUnchanged, nil
	}
	return RuntimeStatusUpdated, nil
}

func checkRuntimeArtifactMetadata(stat unix.Stat_t, artifact runtimeArtifact, expected owner) error {
	if nodeType(stat.Mode) != unix.S_IFREG {
		return ErrUnsafe
	}
	if int(stat.Uid) != expected.uid || int(stat.Gid) != expected.gid || uint32(stat.Mode&0o7777) != artifact.mode || stat.Size < 0 {
		return ErrConflict
	}
	return nil
}

func resyncRuntimeArtifact(parent int, artifact runtimeArtifact, expected owner, config runtimeFilesConfig) error {
	state, err := inspectRuntimeArtifact(parent, artifact, expected)
	if err != nil {
		return err
	}
	if state != RuntimeStatusUnchanged {
		return ErrConflict
	}
	fd, err := unix.Openat(parent, artifact.name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return ErrUnsafe
	}
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		_ = unix.Close(fd)
		return ErrUnavailable
	}
	if err := checkRuntimeArtifactMetadata(stat, artifact, expected); err != nil {
		_ = unix.Close(fd)
		return err
	}
	if err := config.syncFile(fd); err != nil {
		_ = unix.Close(fd)
		return ErrUnavailable
	}
	if err := unix.Close(fd); err != nil {
		return ErrUnavailable
	}
	if err := config.syncDirectory(parent); err != nil {
		return ErrUnavailable
	}
	return nil
}

func persistRuntimeArtifact(ctx context.Context, parent int, artifact runtimeArtifact, wanted RuntimeStatus, config runtimeFilesConfig) (RuntimeStatus, error) {
	if wanted != RuntimeStatusCreated && wanted != RuntimeStatusUpdated {
		return "", ErrUnavailable
	}
	current, err := inspectRuntimeArtifact(parent, artifact, config.root)
	if err != nil {
		return "", err
	}
	if current == RuntimeStatusUnchanged {
		if err := resyncRuntimeArtifact(parent, artifact, config.root, config); err != nil {
			return "", err
		}
		return RuntimeStatusUnchanged, nil
	}
	if wanted == RuntimeStatusCreated && current != RuntimeStatusCreated {
		return "", ErrConflict
	}
	if wanted == RuntimeStatusUpdated && current != RuntimeStatusUpdated {
		return "", ErrConflict
	}
	temporary, err := config.temporaryName()
	if err != nil || temporary == "" || temporary == "." || temporary == ".." || filepath.Base(temporary) != temporary || temporary == artifact.name {
		return "", ErrUnavailable
	}
	fd, err := unix.Openat(parent, temporary, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, artifact.mode)
	if err != nil {
		return "", ErrUnavailable
	}
	file := os.NewFile(uintptr(fd), "carlina-runtime-file")
	if file == nil {
		_ = unix.Close(fd)
		return "", ErrUnavailable
	}
	published := false
	defer func() {
		if !published {
			_ = unix.Unlinkat(parent, temporary, 0)
		}
	}()
	if err := unix.Fchown(fd, config.root.uid, config.root.gid); err != nil {
		_ = file.Close()
		return "", ErrUnavailable
	}
	if err := unix.Fchmod(fd, artifact.mode); err != nil {
		_ = file.Close()
		return "", ErrUnavailable
	}
	if err := checkConvergeContext(ctx); err != nil {
		_ = file.Close()
		return "", err
	}
	if err := config.write(file, artifact.bytes); err != nil {
		_ = file.Close()
		return "", ErrUnavailable
	}
	if err := config.syncFile(fd); err != nil {
		_ = file.Close()
		return "", ErrUnavailable
	}
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil || checkRuntimeArtifactMetadata(stat, artifact, config.root) != nil || stat.Size != int64(len(artifact.bytes)) {
		_ = file.Close()
		return "", ErrUnavailable
	}
	if err := file.Close(); err != nil {
		return "", ErrUnavailable
	}
	if wanted == RuntimeStatusCreated {
		err = config.renameNoReplace(parent, temporary, parent, artifact.name)
	} else {
		err = config.renameReplace(parent, temporary, parent, artifact.name)
	}
	if err != nil {
		if wanted == RuntimeStatusCreated && (errors.Is(err, unix.EEXIST) || errors.Is(err, unix.ENOTEMPTY)) {
			current, inspectErr := inspectRuntimeArtifact(parent, artifact, config.root)
			if inspectErr != nil {
				return "", inspectErr
			}
			if current == RuntimeStatusUnchanged {
				if syncErr := resyncRuntimeArtifact(parent, artifact, config.root, config); syncErr != nil {
					return "", syncErr
				}
				return RuntimeStatusUnchanged, nil
			}
			return "", ErrConflict
		}
		return "", ErrUnavailable
	}
	published = true
	if err := config.syncDirectory(parent); err != nil {
		return "", ErrUnavailable
	}
	finalState, err := inspectRuntimeArtifact(parent, artifact, config.root)
	if err != nil {
		return "", err
	}
	if finalState != RuntimeStatusUnchanged {
		return "", ErrConflict
	}
	return wanted, nil
}

func runtimeResult(statuses []RuntimeStatus) RuntimeFilesResult {
	if len(statuses) != 5 && len(statuses) != 7 {
		return RuntimeFilesResult{}
	}
	result := RuntimeFilesResult{Environment: statuses[0], APIUnit: statuses[1], SourceWorkerUnit: statuses[2], MediaWorkerUnit: statuses[3], CredentialUnit: statuses[4]}
	if len(statuses) == 7 {
		result.ModelUnit = statuses[5]
		result.EmbeddingWorkerUnit = statuses[6]
	}
	return result
}
