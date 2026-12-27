package setupapply

import (
	"context"
	"errors"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

// Stage is a closed, non-sensitive name for one persisted authority record.
type Stage string

const (
	StageInstallation Stage = "installation"
	StageReleaseState Stage = "release_state"
	StageLocalRoots   Stage = "local_roots"
)

// Status is the observable outcome for one authority record.
type Status string

const (
	StatusCreated   Status = "created"
	StatusUnchanged Status = "unchanged"
)

// Input is the complete initial authority set. Each document must already be
// sealed by internal/setup; Apply revalidates and canonical-marshals every
// document before it creates a lock or changes the filesystem.
type Input struct {
	Installation      setup.InstallationDocument
	ReleaseState      setup.ReleaseState
	LocalRootManifest setup.LocalRootManifestDocument
}

// Result contains only closed stage/status values. It deliberately has no
// path, byte, or operating-system error field.
type Result struct {
	Installation Status
	ReleaseState Status
	LocalRoots   Status
}

var (
	// ErrInvalidInput means an authority document was not a complete sealed
	// initial document. It never identifies the offending field or value.
	ErrInvalidInput = errors.New("setup authority input is invalid")
	// ErrConflict means a durable authority file already differs from the exact
	// canonical input or required metadata. Existing authority is never adopted
	// or overwritten.
	ErrConflict = errors.New("setup authority conflicts with installed state")
	// ErrUnsafe means a directory, file, lock, or ownership boundary was not a
	// supported private Linux filesystem object.
	ErrUnsafe = errors.New("setup authority path is unsafe")
	// ErrLockUnavailable means the exclusive setup lock was not acquired before
	// the supplied context ended.
	ErrLockUnavailable = errors.New("setup authority lock is unavailable")
	// ErrUnavailable covers a failed protected write or durability operation
	// without exposing a protected path or syscall detail.
	ErrUnavailable = errors.New("setup authority persistence is unavailable")
	// ErrUnsupported is returned on platforms other than Linux/WSL's Linux
	// kernel contract. The package fails closed rather than claiming portable
	// descriptor-relative/no-follow persistence.
	ErrUnsupported = errors.New("setup authority persistence is unsupported")
)

// Apply persists initial setup authority at the fixed supported locations. It
// requires an effective root caller; the service and host convergence steps
// are intentionally outside this small persistence operation.
func Apply(ctx context.Context, input Input) (Result, error) {
	return applyProduction(ctx, input)
}

type target struct {
	stage Stage
	path  string
	bytes []byte
}

// canonicalTargets completely validates every authority input before a Linux
// adapter can create even the process lock. The release state is specifically
// the sealed generation-zero state for an initial apply; later generation CAS
// belongs to the release adapter.
func canonicalTargets(input Input, installationPath string) ([]target, error) {
	if installationPath == "" {
		return nil, ErrInvalidInput
	}
	installationBytes, err := setup.MarshalInstallationDocument(input.Installation)
	if err != nil {
		return nil, ErrInvalidInput
	}
	releaseStateBytes, err := setup.MarshalReleaseState(input.ReleaseState)
	if err != nil || input.ReleaseState.Generation != 0 {
		return nil, ErrInvalidInput
	}
	localRootsBytes, err := setup.MarshalLocalRootManifestDocument(input.LocalRootManifest)
	if err != nil || input.LocalRootManifest.Generation != 0 || len(input.LocalRootManifest.Roots) != 0 {
		return nil, ErrInvalidInput
	}
	return []target{
		{stage: StageInstallation, path: installationPath, bytes: installationBytes},
		{stage: StageReleaseState, path: input.Installation.ReleaseStateFile, bytes: releaseStateBytes},
		{stage: StageLocalRoots, path: input.Installation.LocalRootManifestFile, bytes: localRootsBytes},
	}, nil
}
