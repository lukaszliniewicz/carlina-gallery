package setupcheck

import (
	"context"
	"path/filepath"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

// InitialHostPreflightStatus is the closed outcome of the read-only host
// qualification that may run before initial setup authority exists. It omits
// paths, package versions, account records, and command diagnostics.
type InitialHostPreflightStatus string

const (
	InitialHostPreflightPass        InitialHostPreflightStatus = "pass"
	InitialHostPreflightUnsupported InitialHostPreflightStatus = "unsupported"
	InitialHostPreflightUnsafe      InitialHostPreflightStatus = "unsafe"
	InitialHostPreflightConflict    InitialHostPreflightStatus = "conflict"
	InitialHostPreflightUnavailable InitialHostPreflightStatus = "unavailable"
)

// InitialHostInspector observes only the fixed host prerequisites for a new
// initial installation. It deliberately does not load installed authority,
// require the service account, inspect runtime/unit contents, check database
// roles or extensions, or establish capacity/topology policy. Those checks
// belong to their later convergers and the post-convergence full inspection.
type InitialHostInspector struct {
	probe          Probe
	infrastructure InfrastructureInspector
}

// NewInitialHostInspector constructs the standard read-only inspector. On
// unsupported platforms its closed probe makes the preflight fail closed.
func NewInitialHostInspector() InitialHostInspector {
	return InitialHostInspector{
		probe:          NewLinuxProbe(),
		infrastructure: NewInfrastructureInspector(),
	}
}

func newInitialHostInspectorForTest(probe Probe, infrastructure InfrastructureInspector) InitialHostInspector {
	return InitialHostInspector{probe: probe, infrastructure: infrastructure}
}

// InspectInitialHost qualifies one sealed installation document for the
// no-mutation portion of initial setup. A missing later-stage object is
// allowed only when its nearest existing ancestor is safe and, for managed
// storage, supplies known supported filesystem evidence.
func (inspector InitialHostInspector) InspectInitialHost(ctx context.Context, document setup.InstallationDocument) InitialHostPreflightStatus {
	if ctx == nil || ctx.Err() != nil || !marshalInstallationValid(document) || inspector.probe == nil || inspector.infrastructure.runner == nil || inspector.infrastructure.unitFiles == nil {
		return InitialHostPreflightUnavailable
	}
	if status := initialHostProfileStatus(inspector.probe, document); status != InitialHostPreflightPass {
		return status
	}
	if status := initialHostInfrastructureStatus(ctx, inspector.infrastructure); status != InitialHostPreflightPass {
		return status
	}

	account, err := inspector.probe.ServiceAccount(fixedServiceIdentity)
	if err != nil {
		return InitialHostPreflightUnavailable
	}
	if account.Exists && !initialHostServiceAccountValid(account) {
		return InitialHostPreflightConflict
	}
	for _, expectation := range initialHostPathExpectations(document) {
		if ctx.Err() != nil {
			return InitialHostPreflightUnavailable
		}
		observation, backing, status := initialHostPathObservation(inspector.probe, expectation.path)
		if status != InitialHostPreflightPass {
			return status
		}
		if observation.Exists {
			if observation.Kind == NodeSymlink || observation.Kind == NodeSpecial {
				return InitialHostPreflightUnsafe
			}
			if !initialHostPathMatches(observation, expectation, account) {
				return InitialHostPreflightConflict
			}
		}
		if expectation.storage {
			if status := initialHostFilesystemStatus(document.Profile, backing.Filesystem); status != InitialHostPreflightPass {
				return status
			}
		}
	}
	return initialHostCurrentLinkStatus(inspector.probe, document.CurrentReleaseLink)
}

func initialHostProfileStatus(probe Probe, document setup.InstallationDocument) InitialHostPreflightStatus {
	host, err := probe.Host()
	if err != nil {
		return InitialHostPreflightUnavailable
	}
	if host.GOOS != "linux" || host.GOARCH != "amd64" || !host.Ubuntu2404 || !host.PID1Systemd {
		return InitialHostPreflightUnsupported
	}
	switch document.Profile {
	case setup.ProfileUbuntu2404:
		if host.Platform == PlatformNative {
			return InitialHostPreflightPass
		}
	case setup.ProfileWSL2:
		if host.Platform == PlatformWSL2 {
			return InitialHostPreflightPass
		}
	}
	return InitialHostPreflightUnsupported
}

func initialHostInfrastructureStatus(ctx context.Context, inspector InfrastructureInspector) InitialHostPreflightStatus {
	for _, status := range []Status{
		inspector.inspectPackages(ctx),
		inspector.inspectICCProfile(),
		inspector.inspectPostgresCluster(ctx),
		inspector.inspectPostgresUnit(ctx),
	} {
		switch status {
		case StatusPass:
			continue
		case StatusFail:
			return InitialHostPreflightConflict
		default:
			return InitialHostPreflightUnavailable
		}
	}
	return InitialHostPreflightPass
}

func initialHostServiceAccountValid(account AccountObservation) bool {
	return account.UID > 0 && account.GID > 0 && account.NoLoginShell && account.NoOrdinaryHome
}

type initialHostPathOwner uint8

const (
	initialHostOwnerRoot initialHostPathOwner = iota + 1
	initialHostOwnerService
	initialHostOwnerRootServiceGroup
)

type initialHostPathExpectation struct {
	path    string
	kind    NodeKind
	owner   initialHostPathOwner
	mode    uint32
	storage bool
}

func initialHostPathExpectations(document setup.InstallationDocument) []initialHostPathExpectation {
	return []initialHostPathExpectation{
		{document.ReleaseRoot, NodeDirectory, initialHostOwnerRoot, 0o755, true},
		{document.MediaStackRoot, NodeDirectory, initialHostOwnerRoot, 0o755, true},
		{document.UnitDirectory, NodeDirectory, initialHostOwnerRoot, 0o755, false},
		{document.DataRoot, NodeDirectory, initialHostOwnerRootServiceGroup, 0o750, true},
		{document.ManagedOriginalsRoot, NodeDirectory, initialHostOwnerService, 0o750, true},
		{document.DerivativesRoot, NodeDirectory, initialHostOwnerService, 0o750, true},
		{document.StagingRoot, NodeDirectory, initialHostOwnerService, 0o750, true},
		{document.QuarantineRoot, NodeDirectory, initialHostOwnerService, 0o750, true},
		{document.BackupRoot, NodeDirectory, initialHostOwnerRoot, 0o700, true},
		{document.RecoveryDirectory, NodeDirectory, initialHostOwnerRoot, 0o700, false},
		{document.ReleaseStateFile, NodeFile, initialHostOwnerRoot, 0o600, false},
		{document.LocalRootManifestFile, NodeFile, initialHostOwnerRoot, 0o600, false},
		{document.EnvironmentFile, NodeFile, initialHostOwnerRoot, 0o600, false},
		{document.ActiveKeyFile, NodeFile, initialHostOwnerService, 0o600, false},
		{document.PreviousKeyManifestFile, NodeFile, initialHostOwnerService, 0o600, false},
	}
}

// initialHostPathObservation keeps the final no-follow observation distinct
// from the closest existing ancestor used to qualify a missing target's safe
// traversal and storage filesystem. This is intentionally not an alias or
// capacity/topology check.
func initialHostPathObservation(probe Probe, path string) (PathObservation, PathObservation, InitialHostPreflightStatus) {
	observation, err := probe.Path(path)
	if err != nil {
		return PathObservation{}, PathObservation{}, InitialHostPreflightUnavailable
	}
	if !observation.AncestorsSafe {
		return PathObservation{}, PathObservation{}, InitialHostPreflightUnsafe
	}
	if observation.Exists {
		return observation, observation, InitialHostPreflightPass
	}
	for parent := filepath.Dir(path); parent != ""; parent = filepath.Dir(parent) {
		parentObservation, err := probe.Path(parent)
		if err != nil {
			return PathObservation{}, PathObservation{}, InitialHostPreflightUnavailable
		}
		if !parentObservation.AncestorsSafe {
			return PathObservation{}, PathObservation{}, InitialHostPreflightUnsafe
		}
		if parentObservation.Exists {
			if parentObservation.Kind != NodeDirectory {
				return PathObservation{}, PathObservation{}, InitialHostPreflightUnsafe
			}
			return observation, parentObservation, InitialHostPreflightPass
		}
		if parent == "/" {
			break
		}
	}
	return PathObservation{}, PathObservation{}, InitialHostPreflightUnavailable
}

func initialHostPathMatches(observation PathObservation, expectation initialHostPathExpectation, account AccountObservation) bool {
	if !observation.AncestorsSafe || observation.Kind != expectation.kind || observation.Mode != expectation.mode {
		return false
	}
	switch expectation.owner {
	case initialHostOwnerRoot:
		return observation.UID == 0 && observation.GID == 0
	case initialHostOwnerService:
		return account.Exists && observation.UID == account.UID && observation.GID == account.GID
	case initialHostOwnerRootServiceGroup:
		return account.Exists && observation.UID == 0 && observation.GID == account.GID
	default:
		return false
	}
}

func initialHostFilesystemStatus(profile setup.Profile, filesystem Filesystem) InitialHostPreflightStatus {
	if filesystem == FilesystemUnknown {
		return InitialHostPreflightUnavailable
	}
	if !supportedLocalFilesystem(profile, filesystem) {
		return InitialHostPreflightUnsupported
	}
	return InitialHostPreflightPass
}

func initialHostCurrentLinkStatus(probe Probe, path string) InitialHostPreflightStatus {
	_, backing, status := initialHostPathObservation(probe, filepath.Dir(path))
	if status != InitialHostPreflightPass || backing.Kind != NodeDirectory {
		return status
	}
	link, err := probe.ReleaseLink(path)
	if err != nil {
		return InitialHostPreflightUnavailable
	}
	if !link.Exists {
		return InitialHostPreflightPass
	}
	// A successful rerun may have reached activation already. The later locked
	// transition verifier binds this link to release state; preflight only
	// permits its one safe root-owned symlink shape and never follows it.
	if !link.AncestorsSafe {
		return InitialHostPreflightUnsafe
	}
	if !link.IsSymlink || link.UID != 0 || link.GID != 0 || link.Inode == 0 || link.Target == "" {
		return InitialHostPreflightConflict
	}
	return InitialHostPreflightPass
}
