//go:build linux

package setupapply

// The default uninstaller is deliberately a small, closed recovery
// coordinator.  Its marker is not a general uninstall journal: it only pins
// the exact installed release/media inventory which this package may remove.

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/cpuinstall"
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimecontract"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

const (
	defaultUninstallMarkerName    = ".carlina-default-uninstall.json"
	defaultUninstallMarkerVersion = 1
	maximumUninstallTreeEntries   = 8192
)

var defaultUninstallClasses = []string{"current-release-link", "immutable-release-trees", "media-stack", "runtime-units"}

type defaultUninstallLifecycle interface {
	StopInitialBaseline(context.Context, setup.InstallationDocument) (InitialBaselineServiceLifecycleResult, error)
	DisableInitialBaseline(context.Context, setup.InstallationDocument) (InitialBaselineServiceLifecycleResult, error)
	DaemonReloadInitialBaseline(context.Context, setup.InstallationDocument) (InitialBaselineServiceLifecycleResult, error)
}

type uninstallLinuxConfig struct {
	publisher     releasePublisherConfig
	runtime       runtimeFilesConfig
	media         mediaStackConfig
	lifecycle     defaultUninstallLifecycle
	removeLocalAI func(context.Context) error
	localAIAbsent func() error
}

type defaultUninstallMarker struct {
	Version            int                     `json:"version"`
	InstallationSHA256 string                  `json:"installation_sha256"`
	Classes            []string                `json:"classes"`
	Units              []string                `json:"units"`
	Current            uninstallReleaseBinding `json:"current"`
	Releases           []uninstallRelease      `json:"releases"`
	Media              []uninstallTreeEntry    `json:"media"`
	Phase              string                  `json:"phase"`
}

type uninstallReleaseBinding struct {
	Revision  string `json:"revision"`
	Digest    string `json:"digest"`
	SchemaMin uint32 `json:"schema_min"`
	SchemaMax uint32 `json:"schema_max"`
}

type uninstallRelease struct {
	Binding uninstallReleaseBinding `json:"binding"`
	Entries []uninstallTreeEntry    `json:"entries"`
}

type uninstallTreeEntry struct {
	Path string `json:"path"`
	Mode uint32 `json:"mode"`
	Dir  bool   `json:"dir"`
}

func uninstallDefault(ctx context.Context) (UninstallResult, error) {
	if os.Geteuid() != 0 {
		return UninstallResult{}, ErrUnavailable
	}
	lifecycle, ok := NewInitialBaselineServiceLifecycleController().(defaultUninstallLifecycle)
	if !ok {
		return UninstallResult{}, ErrUnavailable
	}
	publisher := productionReleasePublisherConfig()
	media := productionMediaStackConfig()
	media.publisher = publisher
	return uninstallDefaultWithConfig(ctx, uninstallLinuxConfig{
		publisher: publisher, runtime: productionRuntimeFilesConfig(), media: media, lifecycle: lifecycle,
		removeLocalAI: cpuinstall.Remove, localAIAbsent: managedCPUAbsent,
	})
}

func uninstallDefaultWithConfig(ctx context.Context, config uninstallLinuxConfig) (UninstallResult, error) {
	if err := validateDefaultUninstallInvocation(ctx, config); err != nil {
		return UninstallResult{}, err
	}
	lock, err := config.publisher.acquireLock(ctx)
	if err != nil || lock == nil {
		return UninstallResult{}, ErrLockUnavailable
	}
	defer lock.Close() //nolint:errcheck
	return uninstallDefaultLocked(ctx, config)
}

func validateDefaultUninstallInvocation(ctx context.Context, config uninstallLinuxConfig) error {
	if ctx == nil || ctx.Err() != nil || config.lifecycle == nil || config.publisher.isRoot == nil || config.publisher.acquireLock == nil ||
		config.publisher.syncFile == nil || config.publisher.syncDirectory == nil || config.publisher.renameNoReplace == nil ||
		config.publisher.renameReplace == nil || config.publisher.stagingName == nil || config.publisher.anchor == "" ||
		config.runtime.isRoot == nil || config.media.runner == nil || config.media.qualify == nil {
		return ErrUnavailable
	}
	if config.publisher.requireRoot && !config.publisher.isRoot() {
		return ErrUnavailable
	}
	return checkConvergeContext(ctx)
}

func uninstallDefaultLocked(ctx context.Context, config uninstallLinuxConfig) (UninstallResult, error) {
	plan, state, err := loadInstalledUpdatePlan(ctx, config.publisher)
	if err != nil {
		return UninstallResult{}, err
	}
	if state.Current == nil || state.Candidate != nil {
		return UninstallResult{}, ErrConflict
	}
	if err := validateInstalledPublishAuthority(plan, config.publisher); err != nil {
		return UninstallResult{}, err
	}
	if err := rejectIncompleteMediaStackUpgradeLocked(plan, config.publisher); err != nil {
		return UninstallResult{}, err
	}
	marker, exists, err := loadDefaultUninstallMarker(plan, config.publisher)
	if err != nil {
		return UninstallResult{}, err
	}
	if exists && marker.Phase == "completed" {
		if err := verifyDefaultUninstallCompleted(plan, state, marker, config); err != nil {
			return UninstallResult{}, err
		}
		return UninstallResult{Status: UninstallStatusUnchanged}, nil
	}
	if !exists {
		marker, err = prepareDefaultUninstallMarker(ctx, plan, state, config)
		if err != nil {
			return UninstallResult{}, err
		}
		if err := persistDefaultUninstallMarker(ctx, plan, nil, marker, config.publisher); err != nil {
			return UninstallResult{}, err
		}
	} else if err := validatePreparedDefaultUninstallMarker(ctx, plan, state, marker, config); err != nil {
		return UninstallResult{}, err
	}

	if marker.Phase == "prepared" {
		if err := checkConvergeContext(ctx); err != nil {
			return UninstallResult{}, err
		}
		if result, err := config.lifecycle.StopInitialBaseline(ctx, plan.Authority.Installation); err != nil || result.Status != InitialBaselineServiceLifecycleStatusCompleted {
			return UninstallResult{}, ErrUnavailable
		}
		if result, err := config.lifecycle.DisableInitialBaseline(ctx, plan.Authority.Installation); err != nil || result.Status != InitialBaselineServiceLifecycleStatusCompleted {
			return UninstallResult{}, ErrUnavailable
		}
		disabled := marker
		disabled.Phase = "services-disabled"
		if err := persistDefaultUninstallMarker(ctx, plan, &marker, disabled, config.publisher); err != nil {
			return UninstallResult{}, err
		}
		marker = disabled
	}
	if err := removeDefaultUninstallUnits(ctx, plan, config); err != nil {
		return UninstallResult{}, err
	}
	if result, err := config.lifecycle.DaemonReloadInitialBaseline(ctx, plan.Authority.Installation); err != nil || result.Status != InitialBaselineServiceLifecycleStatusCompleted {
		return UninstallResult{}, ErrUnavailable
	}
	if err := removeDefaultUninstallMedia(ctx, plan, marker, config); err != nil {
		return UninstallResult{}, err
	}
	if plan.Authority.Installation.LocalAI {
		if config.removeLocalAI == nil {
			return UninstallResult{}, ErrUnavailable
		}
		if err := config.removeLocalAI(ctx); err != nil {
			return UninstallResult{}, ErrUnavailable
		}
	}
	if err := removeDefaultUninstallCurrentLink(plan, marker, config.publisher); err != nil {
		return UninstallResult{}, err
	}
	if err := removeDefaultUninstallReleases(ctx, plan, marker, config.publisher); err != nil {
		return UninstallResult{}, err
	}
	completed := marker
	completed.Phase = "completed"
	if err := persistDefaultUninstallMarker(ctx, plan, &marker, completed, config.publisher); err != nil {
		return UninstallResult{}, err
	}
	return UninstallResult{Status: UninstallStatusCompleted}, nil
}

func prepareDefaultUninstallMarker(ctx context.Context, plan InitialPlan, state setup.ReleaseState, config uninstallLinuxConfig) (defaultUninstallMarker, error) {
	if err := verifyTransitionRelease(ctx, plan, transitionRecordBinding(state.Current), releaseTransitionConfig{publisher: config.publisher}); err != nil {
		return defaultUninstallMarker{}, err
	}
	if err := verifyDefaultUninstallCurrentLink(plan, state.Current, config.publisher); err != nil {
		return defaultUninstallMarker{}, err
	}
	releases, err := inspectDefaultUninstallReleases(ctx, plan, state, config.publisher)
	if err != nil {
		return defaultUninstallMarker{}, err
	}
	if err := inspectDefaultUninstallUnits(plan, config.runtime); err != nil {
		return defaultUninstallMarker{}, err
	}
	media, err := inspectDefaultUninstallMedia(ctx, plan, config)
	if err != nil {
		return defaultUninstallMarker{}, err
	}
	installation, err := setup.MarshalInstallationDocument(plan.Authority.Installation)
	if err != nil {
		return defaultUninstallMarker{}, ErrConflict
	}
	digest := sha256.Sum256(installation)
	units, err := runtimecontract.InitialBaselineLifecycleUnitsFor(plan.Authority.Installation)
	if err != nil {
		return defaultUninstallMarker{}, ErrConflict
	}
	return defaultUninstallMarker{
		Version: defaultUninstallMarkerVersion, InstallationSHA256: hex.EncodeToString(digest[:]),
		Classes: append([]string(nil), defaultUninstallClasses...), Units: units,
		Current: uninstallBinding(transitionRecordBinding(state.Current)), Releases: releases, Media: media, Phase: "prepared",
	}, nil
}

func uninstallBinding(binding transitionReleaseBinding) uninstallReleaseBinding {
	return uninstallReleaseBinding{Revision: binding.revision, Digest: binding.digest, SchemaMin: binding.schemaMin, SchemaMax: binding.schemaMax}
}

func validatePreparedDefaultUninstallMarker(ctx context.Context, plan InitialPlan, state setup.ReleaseState, marker defaultUninstallMarker, config uninstallLinuxConfig) error {
	if err := validateDefaultUninstallMarker(plan, marker); err != nil || (marker.Phase != "prepared" && marker.Phase != "services-disabled") ||
		marker.Current != uninstallBinding(transitionRecordBinding(state.Current)) {
		return ErrConflict
	}
	if marker.Phase == "prepared" {
		fresh, err := prepareDefaultUninstallMarker(ctx, plan, state, config)
		if err != nil {
			return err
		}
		actual, actualErr := marshalDefaultUninstallMarker(marker)
		expected, expectedErr := marshalDefaultUninstallMarker(fresh)
		if actualErr != nil || expectedErr != nil || !bytes.Equal(actual, expected) {
			return ErrConflict
		}
		return nil
	}
	// A prepared marker permits only the exact normal targets or their one
	// deterministic quarantine names.  This is the crash-resume evidence.
	return verifyDefaultUninstallPreparedTopology(ctx, plan, marker, config)
}

func validateDefaultUninstallMarker(plan InitialPlan, marker defaultUninstallMarker) error {
	installation, err := setup.MarshalInstallationDocument(plan.Authority.Installation)
	if err != nil {
		return ErrConflict
	}
	digest := sha256.Sum256(installation)
	units, err := runtimecontract.InitialBaselineLifecycleUnitsFor(plan.Authority.Installation)
	if err != nil {
		return ErrConflict
	}
	if marker.Version != defaultUninstallMarkerVersion || marker.InstallationSHA256 != hex.EncodeToString(digest[:]) ||
		!sameUninstallStrings(marker.Classes, defaultUninstallClasses) || !sameUninstallStrings(marker.Units, units) ||
		(marker.Phase != "prepared" && marker.Phase != "services-disabled" && marker.Phase != "completed") || !validUninstallBinding(marker.Current) || len(marker.Releases) == 0 {
		return ErrConflict
	}
	seen := make(map[string]struct{}, len(marker.Releases))
	for _, release := range marker.Releases {
		if !validUninstallBinding(release.Binding) || release.Binding.Revision == "" || !validUninstallTreeEntries(release.Entries) {
			return ErrConflict
		}
		if _, ok := seen[release.Binding.Revision]; ok {
			return ErrConflict
		}
		seen[release.Binding.Revision] = struct{}{}
	}
	matchingCurrent := false
	for _, release := range marker.Releases {
		if release.Binding == marker.Current {
			matchingCurrent = true
			break
		}
	}
	if _, ok := seen[marker.Current.Revision]; !ok || !matchingCurrent || !validUninstallTreeEntries(marker.Media) {
		return ErrConflict
	}
	return nil
}

func validUninstallBinding(binding uninstallReleaseBinding) bool {
	return binding.Revision != "" && binding.Digest != "" && binding.SchemaMin > 0 && binding.SchemaMax >= binding.SchemaMin
}

func sameUninstallStrings(actual, expected []string) bool {
	if len(actual) != len(expected) {
		return false
	}
	for i := range expected {
		if actual[i] != expected[i] {
			return false
		}
	}
	return true
}

func validUninstallTreeEntries(entries []uninstallTreeEntry) bool {
	if len(entries) > maximumUninstallTreeEntries {
		return false
	}
	previous := ""
	for _, entry := range entries {
		if entry.Path == "" || path.Clean(entry.Path) != entry.Path || path.IsAbs(entry.Path) || entry.Path <= previous ||
			(!entry.Dir && entry.Mode != 0o600 && entry.Mode != 0o644 && entry.Mode != 0o755) || (entry.Dir && entry.Mode != 0o755) {
			return false
		}
		previous = entry.Path
	}
	return true
}

func defaultUninstallMarkerPath(plan InitialPlan) string {
	return filepath.Join(plan.Authority.Installation.RecoveryDirectory, defaultUninstallMarkerName)
}

func loadDefaultUninstallMarker(plan InitialPlan, publisher releasePublisherConfig) (defaultUninstallMarker, bool, error) {
	parent, name, err := openParent(defaultUninstallMarkerPath(plan), applyConfig{anchor: publisher.anchor, owner: publisher.root}, false, parentContract{owner: publisher.root, mode: privateDirectoryMode})
	if err != nil {
		return defaultUninstallMarker{}, false, normalizeError(err)
	}
	defer unix.Close(parent) //nolint:errcheck
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(err, unix.ENOENT) {
		return defaultUninstallMarker{}, false, nil
	}
	if err != nil {
		return defaultUninstallMarker{}, false, ErrUnsafe
	}
	defer unix.Close(fd) //nolint:errcheck
	var stat unix.Stat_t
	if unix.Fstat(fd, &stat) != nil || nodeType(stat.Mode) != unix.S_IFREG || int(stat.Uid) != publisher.root.uid || int(stat.Gid) != publisher.root.gid || uint32(stat.Mode&0o7777) != publishStateMode || stat.Size < 0 || stat.Size > maximumPublishStateBytes {
		return defaultUninstallMarker{}, false, ErrConflict
	}
	encoded, err := readExactFD(fd, int(stat.Size))
	if err != nil {
		return defaultUninstallMarker{}, false, ErrConflict
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.DisallowUnknownFields()
	var marker defaultUninstallMarker
	if decoder.Decode(&marker) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return defaultUninstallMarker{}, false, ErrConflict
	}
	return marker, true, nil
}

// rejectIncompleteDefaultUninstallLocked is the common setup-mutation fence.
// Callers already hold the one setup lock. A completed tombstone is compatible
// with an explicit later install/update; only an operation that may still own
// stopped services or staged deletion targets blocks competing mutations.
func rejectIncompleteDefaultUninstallLocked(plan InitialPlan, publisher releasePublisherConfig) error {
	marker, exists, err := loadDefaultUninstallMarker(plan, publisher)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	if err := validateDefaultUninstallMarker(plan, marker); err != nil {
		return err
	}
	if marker.Phase != "completed" {
		return ErrConflict
	}
	return nil
}

func marshalDefaultUninstallMarker(marker defaultUninstallMarker) ([]byte, error) {
	encoded, err := json.Marshal(marker)
	if err != nil || int64(len(encoded)) > maximumPublishStateBytes {
		return nil, ErrUnavailable
	}
	return encoded, nil
}

func persistDefaultUninstallMarker(ctx context.Context, plan InitialPlan, expected *defaultUninstallMarker, marker defaultUninstallMarker, publisher releasePublisherConfig) error {
	encoded, err := marshalDefaultUninstallMarker(marker)
	if err != nil {
		return err
	}
	if expected != nil {
		old, err := marshalDefaultUninstallMarker(*expected)
		if err != nil {
			return err
		}
		contents, version, err := readPublishProtectedFile(defaultUninstallMarkerPath(plan), privateDirectoryMode, publisher)
		if err != nil || !bytes.Equal(contents, old) {
			return ErrConflict
		}
		return persistPublishStateCAS(ctx, defaultUninstallMarkerPath(plan), contents, version, encoded, publisher)
	}
	_, err = convergeCleanRestoreAuthorityTarget(ctx, target{stage: StageReleaseState, path: defaultUninstallMarkerPath(plan), bytes: encoded}, applyConfig{anchor: publisher.anchor, owner: publisher.root, syncFile: publisher.syncFile, syncDirectory: publisher.syncDirectory, renameNoReplace: publisher.renameNoReplace, now: publisher.now})
	return err
}

func verifyDefaultUninstallCurrentLink(plan InitialPlan, record *setup.ReleaseRecord, publisher releasePublisherConfig) error {
	if record == nil {
		return ErrConflict
	}
	parent, name, err := openTransitionLinkParent(plan.Authority.Installation.CurrentReleaseLink, releaseTransitionConfig{publisher: publisher})
	if err != nil {
		return err
	}
	defer unix.Close(parent) //nolint:errcheck
	link, err := observeTransitionLink(parent, name, publisher.root)
	relative, targetErr := canonicalTransitionTarget(plan.Authority.Installation, record.Revision)
	if targetErr != nil || err != nil || !link.exists || !transitionTargetMatches(link.target, relative, transitionRecordAbsoluteTarget(plan.Authority.Installation, record), "", "") {
		return ErrConflict
	}
	return nil
}

func inspectDefaultUninstallReleases(ctx context.Context, plan InitialPlan, state setup.ReleaseState, publisher releasePublisherConfig) ([]uninstallRelease, error) {
	root, err := openDefaultUninstallDirectory(plan.Authority.Installation.ReleaseRoot, publisher, publishDirectoryMode)
	if err != nil {
		return nil, err
	}
	defer unix.Close(root) //nolint:errcheck
	names, err := defaultUninstallDirectoryNames(root)
	if err != nil {
		return nil, err
	}
	if len(names) == 0 {
		return nil, ErrConflict
	}
	required := make(map[string]transitionReleaseBinding, 2)
	required[state.Current.Revision] = transitionRecordBinding(state.Current)
	if state.Previous != nil {
		required[state.Previous.Revision] = transitionRecordBinding(state.Previous)
	}
	releases := make([]uninstallRelease, 0, len(names))
	for _, name := range names {
		release, err := inspectDefaultUninstallRelease(ctx, plan, name, publisher)
		if err != nil {
			return nil, err
		}
		if expected, ok := required[name]; ok {
			if release.Binding != uninstallBinding(expected) {
				return nil, ErrConflict
			}
			delete(required, name)
		}
		releases = append(releases, release)
	}
	if len(required) != 0 {
		return nil, ErrConflict
	}
	return releases, nil
}

func inspectDefaultUninstallRelease(ctx context.Context, plan InitialPlan, revision string, publisher releasePublisherConfig) (uninstallRelease, error) {
	if revision == "" || filepath.Base(revision) != revision || filepath.Clean(revision) != revision {
		return uninstallRelease{}, ErrConflict
	}
	root := filepath.Join(plan.Authority.Installation.ReleaseRoot, revision)
	source, err := openPublishSourceRoot(root)
	if err != nil {
		return uninstallRelease{}, ErrConflict
	}
	defer unix.Close(source.fd) //nolint:errcheck
	manifestBytes, signature, manifest, err := readPublishEnvelope(ctx, source)
	if err != nil || len(signature) != ed25519.SignatureSize || !validPublishManifestBounds(manifest) ||
		setup.VerifyReleaseManifest(manifest, signature, plan.Authority.Installation.ReleaseTrustKeyID, cloneReleaseTrust(publisher.trustKeys)) != nil ||
		ValidateReleaseRuntimePayloadManifest(plan, manifest) != nil ||
		validatePublishSourceTree(ctx, source, manifest, manifestBytes, signature) != nil {
		return uninstallRelease{}, ErrConflict
	}
	digest, err := setup.ReleaseManifestDigest(manifest)
	if err != nil || manifest.Revision != revision || !publisher.verifyTree(ctx, root, manifestBytes, signature, manifest) {
		return uninstallRelease{}, ErrConflict
	}
	entries, err := inspectDefaultUninstallTree(source.fd, publisher.root)
	if err != nil {
		return uninstallRelease{}, err
	}
	return uninstallRelease{Binding: uninstallReleaseBinding{
		Revision: manifest.Revision, Digest: digest, SchemaMin: manifest.SchemaMin, SchemaMax: manifest.SchemaMax,
	}, Entries: entries}, nil
}

func openDefaultUninstallDirectory(target string, publisher releasePublisherConfig, mode uint32) (int, error) {
	parent, name, err := openParent(target, applyConfig{anchor: publisher.anchor, owner: publisher.root}, false, parentContract{owner: publisher.root, mode: mode})
	if err != nil {
		return -1, normalizeError(err)
	}
	defer unix.Close(parent) //nolint:errcheck
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return -1, ErrUnsafe
	}
	var stat unix.Stat_t
	if unix.Fstat(fd, &stat) != nil || nodeType(stat.Mode) != unix.S_IFDIR || int(stat.Uid) != publisher.root.uid || int(stat.Gid) != publisher.root.gid || uint32(stat.Mode&0o7777) != mode {
		_ = unix.Close(fd)
		return -1, ErrConflict
	}
	return fd, nil
}

func inspectDefaultUninstallUnits(plan InitialPlan, runtime runtimeFilesConfig) error {
	rendered, err := RenderRuntimeFiles(plan)
	if err != nil {
		return err
	}
	artifacts, err := runtimeArtifacts(plan, rendered)
	if err != nil {
		return err
	}
	units, namesErr := runtimecontract.InitialBaselineLifecycleUnitsFor(plan.Authority.Installation)
	if namesErr != nil || len(artifacts) != len(units)+1 {
		return ErrConflict
	}
	for _, artifact := range artifacts[1:] {
		parent, err := openRuntimeParent(artifact, runtime)
		if err != nil {
			return err
		}
		status, inspectErr := inspectRuntimeArtifact(parent, artifact, runtime.root)
		closeErr := unix.Close(parent)
		if inspectErr != nil || closeErr != nil || status != RuntimeStatusUnchanged {
			return ErrConflict
		}
	}
	return nil
}

func inspectDefaultUninstallMedia(ctx context.Context, plan InitialPlan, config uninstallLinuxConfig) ([]uninstallTreeEntry, error) {
	if err := validateMediaStackInvocation(ctx, plan, "", mediaStackTargetCurrent, config.media); err != nil {
		return nil, err
	}
	_, _, state, err := readPublishState(plan.Authority.Installation.ReleaseStateFile, config.publisher)
	if err != nil {
		return nil, err
	}
	binding, err := selectMediaStackRelease(state, mediaStackTargetCurrent, "")
	if err != nil {
		return nil, err
	}
	inputs, request, err := openVerifiedMediaStackInputs(ctx, plan, binding, config.media)
	if err != nil {
		return nil, err
	}
	defer inputs.close()
	observation, err := config.media.runner.verify(ctx, request)
	if err != nil || observation != mediaStackExact {
		return nil, ErrConflict
	}
	if err := config.media.qualify(ctx, plan); err != nil {
		return nil, ErrUnavailable
	}
	root, err := openDefaultUninstallDirectory(plan.Authority.Installation.MediaStackRoot, config.publisher, publishDirectoryMode)
	if err != nil {
		return nil, err
	}
	defer unix.Close(root) //nolint:errcheck
	return inspectDefaultUninstallTree(root, config.publisher.root)
}

func inspectDefaultUninstallTree(root int, expected owner) ([]uninstallTreeEntry, error) {
	identity, err := publishIdentityForFD(root)
	if err != nil || identity.kind != unix.S_IFDIR || identity.mode != publishDirectoryMode || !identity.mountKnown {
		return nil, ErrConflict
	}
	var stat unix.Stat_t
	if unix.Fstat(root, &stat) != nil || int(stat.Uid) != expected.uid || int(stat.Gid) != expected.gid {
		return nil, ErrConflict
	}
	entries := make([]uninstallTreeEntry, 0)
	if err := inspectDefaultUninstallTreeDirectory(root, "", identity.mountID, expected, &entries); err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	if !validUninstallTreeEntries(entries) {
		return nil, ErrConflict
	}
	return entries, nil
}

func inspectDefaultUninstallTreeDirectory(directory int, prefix string, mountID uint64, expected owner, entries *[]uninstallTreeEntry) error {
	names, err := defaultUninstallDirectoryNames(directory)
	if err != nil {
		return err
	}
	for _, name := range names {
		if len(*entries) >= maximumUninstallTreeEntries {
			return ErrConflict
		}
		fd, err := unix.Openat(directory, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
		if err != nil {
			return ErrUnsafe
		}
		identity, identityErr := publishIdentityForFD(fd)
		var stat unix.Stat_t
		statErr := unix.Fstat(fd, &stat)
		entryPath := name
		if prefix != "" {
			entryPath = prefix + "/" + name
		}
		if identityErr != nil || statErr != nil || identity.mountID != mountID || int(stat.Uid) != expected.uid || int(stat.Gid) != expected.gid {
			_ = unix.Close(fd)
			return ErrConflict
		}
		switch identity.kind {
		case unix.S_IFDIR:
			if identity.mode != publishDirectoryMode {
				_ = unix.Close(fd)
				return ErrConflict
			}
			*entries = append(*entries, uninstallTreeEntry{Path: entryPath, Mode: identity.mode, Dir: true})
			err = inspectDefaultUninstallTreeDirectory(fd, entryPath, mountID, expected, entries)
		case unix.S_IFREG:
			if identity.mode != 0o600 && identity.mode != 0o644 && identity.mode != 0o755 {
				err = ErrConflict
			} else {
				*entries = append(*entries, uninstallTreeEntry{Path: entryPath, Mode: identity.mode})
			}
		default:
			err = ErrUnsafe
		}
		closeErr := unix.Close(fd)
		if err != nil {
			return err
		}
		if closeErr != nil {
			return ErrUnavailable
		}
	}
	return nil
}

func defaultUninstallDirectoryNames(fd int) ([]string, error) {
	readFD, err := unix.Openat(fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, ErrUnsafe
	}
	directory := os.NewFile(uintptr(readFD), "carlina-uninstall-directory")
	if directory == nil {
		_ = unix.Close(readFD)
		return nil, ErrUnavailable
	}
	defer directory.Close() //nolint:errcheck
	names := make([]string, 0)
	for {
		entries, readErr := directory.ReadDir(publishSourceDirectoryReadBatch)
		if readErr != nil && readErr != io.EOF {
			return nil, ErrUnavailable
		}
		for _, entry := range entries {
			name := entry.Name()
			if name == "" || name == "." || name == ".." || path.Base(name) != name {
				return nil, ErrUnsafe
			}
			names = append(names, name)
			if len(names) > maximumUninstallTreeEntries {
				return nil, ErrConflict
			}
		}
		if readErr == io.EOF {
			break
		}
		if len(entries) == 0 {
			return nil, ErrUnavailable
		}
	}
	sort.Strings(names)
	for i := 1; i < len(names); i++ {
		if names[i] == names[i-1] {
			return nil, ErrConflict
		}
	}
	return names, nil
}

func removeDefaultUninstallUnits(ctx context.Context, plan InitialPlan, config uninstallLinuxConfig) error {
	rendered, err := RenderRuntimeFiles(plan)
	if err != nil {
		return err
	}
	artifacts, err := runtimeArtifacts(plan, rendered)
	if err != nil {
		return err
	}
	for _, artifact := range artifacts[1:] {
		if err := checkConvergeContext(ctx); err != nil {
			return err
		}
		parent, err := openRuntimeParent(artifact, config.runtime)
		if err != nil {
			return err
		}
		status, inspectErr := inspectRuntimeArtifact(parent, artifact, config.runtime.root)
		if inspectErr != nil {
			_ = unix.Close(parent)
			return inspectErr
		}
		if status == RuntimeStatusCreated {
			if unix.Close(parent) != nil {
				return ErrUnavailable
			}
			continue
		}
		if status != RuntimeStatusUnchanged {
			_ = unix.Close(parent)
			return ErrConflict
		}
		if err := unix.Unlinkat(parent, artifact.name, 0); err != nil {
			_ = unix.Close(parent)
			return ErrUnavailable
		}
		if err := config.publisher.syncDirectory(parent); err != nil {
			_ = unix.Close(parent)
			return ErrUnavailable
		}
		if err := unix.Close(parent); err != nil {
			return ErrUnavailable
		}
	}
	return nil
}

func removeDefaultUninstallCurrentLink(plan InitialPlan, marker defaultUninstallMarker, publisher releasePublisherConfig) error {
	parent, name, err := openTransitionLinkParent(plan.Authority.Installation.CurrentReleaseLink, releaseTransitionConfig{publisher: publisher})
	if err != nil {
		return err
	}
	defer unix.Close(parent) //nolint:errcheck
	link, err := observeTransitionLink(parent, name, publisher.root)
	if err != nil {
		return err
	}
	if !link.exists {
		return nil
	}
	record := &setup.ReleaseRecord{Revision: marker.Current.Revision}
	relative, targetErr := canonicalTransitionTarget(plan.Authority.Installation, record.Revision)
	if targetErr != nil || !transitionTargetMatches(link.target, relative, transitionRecordAbsoluteTarget(plan.Authority.Installation, record), "", "") {
		return ErrConflict
	}
	if err := unix.Unlinkat(parent, name, 0); err != nil {
		return ErrUnavailable
	}
	if err := publisher.syncDirectory(parent); err != nil {
		return ErrUnavailable
	}
	return nil
}

func removeDefaultUninstallReleases(ctx context.Context, plan InitialPlan, marker defaultUninstallMarker, publisher releasePublisherConfig) error {
	root, err := openDefaultUninstallDirectory(plan.Authority.Installation.ReleaseRoot, publisher, publishDirectoryMode)
	if err != nil {
		return err
	}
	defer unix.Close(root) //nolint:errcheck
	allowed := make(map[string]uninstallRelease, len(marker.Releases)*2)
	for _, release := range marker.Releases {
		allowed[release.Binding.Revision] = release
		allowed[defaultUninstallReleaseStageName(marker, release.Binding.Revision)] = release
	}
	names, err := defaultUninstallDirectoryNames(root)
	if err != nil {
		return err
	}
	for _, name := range names {
		if _, ok := allowed[name]; !ok {
			return ErrConflict
		}
	}
	for _, release := range marker.Releases {
		if err := checkConvergeContext(ctx); err != nil {
			return err
		}
		normal, stage := release.Binding.Revision, defaultUninstallReleaseStageName(marker, release.Binding.Revision)
		normalExists, err := defaultUninstallEntryExists(root, normal)
		if err != nil {
			return err
		}
		stageExists, err := defaultUninstallEntryExists(root, stage)
		if err != nil {
			return err
		}
		if normalExists && stageExists {
			return ErrConflict
		}
		if normalExists {
			// The normal target must still be the sealed release tree; a stale
			// marker must never authorize deleting an arbitrary replacement.
			binding := transitionReleaseBinding{revision: release.Binding.Revision, digest: release.Binding.Digest, schemaMin: release.Binding.SchemaMin, schemaMax: release.Binding.SchemaMax}
			if err := verifyTransitionRelease(ctx, plan, binding, releaseTransitionConfig{publisher: publisher}); err != nil {
				return err
			}
			fd, err := unix.Openat(root, normal, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
			if err != nil {
				return ErrUnsafe
			}
			entries, inspectErr := inspectDefaultUninstallTree(fd, publisher.root)
			closeErr := unix.Close(fd)
			if inspectErr != nil || closeErr != nil || !sameUninstallEntries(entries, release.Entries) {
				return ErrConflict
			}
			if err := publisher.renameNoReplace(root, normal, root, stage); err != nil {
				return ErrUnavailable
			}
			if err := publisher.syncDirectory(root); err != nil {
				return ErrUnavailable
			}
			stageExists = true
		}
		if stageExists {
			if err := removeDefaultUninstallTree(root, stage, release.Entries, publisher); err != nil {
				return err
			}
		}
	}
	return nil
}

func defaultUninstallReleaseStageName(marker defaultUninstallMarker, revision string) string {
	sum := sha256.Sum256([]byte(marker.InstallationSHA256 + "\x00" + revision))
	return ".carlina-uninstall-release-" + hex.EncodeToString(sum[:16])
}

func removeDefaultUninstallMedia(ctx context.Context, plan InitialPlan, marker defaultUninstallMarker, config uninstallLinuxConfig) error {
	document := plan.Authority.Installation
	parent, name, err := openParent(document.MediaStackRoot, applyConfig{anchor: config.publisher.anchor, owner: config.publisher.root}, false, parentContract{owner: config.publisher.root, mode: publishDirectoryMode})
	if err != nil {
		return normalizeError(err)
	}
	defer unix.Close(parent) //nolint:errcheck
	stage := defaultUninstallMediaStageName(marker)
	normalExists, err := defaultUninstallEntryExists(parent, name)
	if err != nil {
		return err
	}
	stageExists, err := defaultUninstallEntryExists(parent, stage)
	if err != nil {
		return err
	}
	if normalExists && stageExists {
		return ErrConflict
	}
	if normalExists {
		entries, err := inspectDefaultUninstallMedia(ctx, plan, config)
		if err != nil || !sameUninstallEntries(entries, marker.Media) {
			return ErrConflict
		}
		if err := config.publisher.renameNoReplace(parent, name, parent, stage); err != nil {
			return ErrUnavailable
		}
		if err := config.publisher.syncDirectory(parent); err != nil {
			return ErrUnavailable
		}
		stageExists = true
	}
	if stageExists {
		return removeDefaultUninstallTree(parent, stage, marker.Media, config.publisher)
	}
	return nil
}

func defaultUninstallMediaStageName(marker defaultUninstallMarker) string {
	sum := sha256.Sum256([]byte(marker.InstallationSHA256 + "\x00media"))
	return ".carlina-uninstall-media-" + hex.EncodeToString(sum[:16])
}

func defaultUninstallEntryExists(parent int, name string) (bool, error) {
	fd, err := unix.Openat(parent, name, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil {
		return false, ErrUnsafe
	}
	if err := unix.Close(fd); err != nil {
		return false, ErrUnavailable
	}
	return true, nil
}

func sameUninstallEntries(actual, expected []uninstallTreeEntry) bool {
	if len(actual) != len(expected) {
		return false
	}
	for i := range actual {
		if actual[i] != expected[i] {
			return false
		}
	}
	return true
}

// removeDefaultUninstallTree first proves the remaining tree is a subset of
// the marker inventory.  Each unlink is immediately followed by a parent
// fsync, leaving a safe, deterministic subset after an interruption.
func removeDefaultUninstallTree(parent int, name string, expected []uninstallTreeEntry, publisher releasePublisherConfig) error {
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return ErrUnsafe
	}
	actual, inspectErr := inspectDefaultUninstallTree(fd, publisher.root)
	if inspectErr != nil {
		_ = unix.Close(fd)
		return inspectErr
	}
	if !uninstallEntriesSubset(actual, expected) {
		_ = unix.Close(fd)
		return ErrConflict
	}
	ordered := append([]uninstallTreeEntry(nil), expected...)
	sort.Slice(ordered, func(i, j int) bool {
		left, right := strings.Count(ordered[i].Path, "/"), strings.Count(ordered[j].Path, "/")
		if left != right {
			return left > right
		}
		return ordered[i].Path > ordered[j].Path
	})
	for _, entry := range ordered {
		if !uninstallEntryPresent(actual, entry) {
			continue
		}
		entryParent, entryName, err := openPublishRelativeParentForUninstall(fd, entry.Path, publisher.root)
		if err != nil {
			_ = unix.Close(fd)
			return err
		}
		flags := 0
		if entry.Dir {
			flags = unix.AT_REMOVEDIR
		}
		err = unix.Unlinkat(entryParent, entryName, flags)
		if err == nil {
			err = publisher.syncDirectory(entryParent)
		}
		closeErr := unix.Close(entryParent)
		if err != nil {
			_ = unix.Close(fd)
			return ErrUnavailable
		}
		if closeErr != nil {
			_ = unix.Close(fd)
			return ErrUnavailable
		}
	}
	if err := unix.Close(fd); err != nil {
		return ErrUnavailable
	}
	if err := unix.Unlinkat(parent, name, unix.AT_REMOVEDIR); err != nil {
		return ErrUnavailable
	}
	if err := publisher.syncDirectory(parent); err != nil {
		return ErrUnavailable
	}
	return nil
}

func uninstallEntriesSubset(actual, expected []uninstallTreeEntry) bool {
	wanted := make(map[string]uninstallTreeEntry, len(expected))
	for _, entry := range expected {
		wanted[entry.Path] = entry
	}
	for _, entry := range actual {
		if wanted[entry.Path] != entry {
			return false
		}
	}
	return true
}

func uninstallEntryPresent(entries []uninstallTreeEntry, wanted uninstallTreeEntry) bool {
	for _, entry := range entries {
		if entry == wanted {
			return true
		}
	}
	return false
}

func openPublishRelativeParentForUninstall(root int, relative string, expected owner) (int, string, error) {
	if relative == "" || path.Clean(relative) != relative || path.IsAbs(relative) {
		return -1, "", ErrUnsafe
	}
	parts := strings.Split(relative, "/")
	current, err := unix.Dup(root)
	if err != nil {
		return -1, "", ErrUnavailable
	}
	rootIdentity, err := publishIdentityForFD(current)
	if err != nil || rootIdentity.kind != unix.S_IFDIR || rootIdentity.mode != publishDirectoryMode {
		_ = unix.Close(current)
		return -1, "", ErrConflict
	}
	for _, component := range parts[:len(parts)-1] {
		if component == "" || component == "." || component == ".." {
			_ = unix.Close(current)
			return -1, "", ErrUnsafe
		}
		next, openErr := unix.Openat(current, component, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		_ = unix.Close(current)
		if openErr != nil {
			return -1, "", ErrUnsafe
		}
		identity, identityErr := publishIdentityForFD(next)
		var stat unix.Stat_t
		statErr := unix.Fstat(next, &stat)
		if identityErr != nil || statErr != nil || identity.kind != unix.S_IFDIR || identity.mode != publishDirectoryMode || identity.mountID != rootIdentity.mountID || int(stat.Uid) != expected.uid || int(stat.Gid) != expected.gid {
			_ = unix.Close(next)
			return -1, "", ErrConflict
		}
		current = next
	}
	name := parts[len(parts)-1]
	if name == "" || name == "." || name == ".." {
		_ = unix.Close(current)
		return -1, "", ErrUnsafe
	}
	return current, name, nil
}

func verifyDefaultUninstallPreparedTopology(ctx context.Context, plan InitialPlan, marker defaultUninstallMarker, config uninstallLinuxConfig) error {
	if err := inspectDefaultUninstallUnitsPrepared(plan, config.runtime); err != nil {
		return err
	}
	if err := verifyDefaultUninstallCurrentLinkPrepared(plan, marker, config.publisher); err != nil {
		return err
	}
	root, err := openDefaultUninstallDirectory(plan.Authority.Installation.ReleaseRoot, config.publisher, publishDirectoryMode)
	if err != nil {
		return err
	}
	defer unix.Close(root) //nolint:errcheck
	allowed := make(map[string]uninstallRelease, len(marker.Releases)*2)
	for _, release := range marker.Releases {
		allowed[release.Binding.Revision] = release
		allowed[defaultUninstallReleaseStageName(marker, release.Binding.Revision)] = release
	}
	names, err := defaultUninstallDirectoryNames(root)
	if err != nil {
		return err
	}
	for _, name := range names {
		release, ok := allowed[name]
		if !ok {
			return ErrConflict
		}
		fd, err := unix.Openat(root, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if err != nil {
			return ErrUnsafe
		}
		entries, inspectErr := inspectDefaultUninstallTree(fd, config.publisher.root)
		closeErr := unix.Close(fd)
		if inspectErr != nil || closeErr != nil || !uninstallEntriesSubset(entries, release.Entries) {
			return ErrConflict
		}
	}
	return verifyDefaultUninstallMediaPrepared(ctx, plan, marker, config)
}

func inspectDefaultUninstallUnitsPrepared(plan InitialPlan, runtime runtimeFilesConfig) error {
	rendered, err := RenderRuntimeFiles(plan)
	if err != nil {
		return err
	}
	artifacts, err := runtimeArtifacts(plan, rendered)
	if err != nil {
		return err
	}
	for _, artifact := range artifacts[1:] {
		parent, err := openRuntimeParent(artifact, runtime)
		if err != nil {
			return err
		}
		status, inspectErr := inspectRuntimeArtifact(parent, artifact, runtime.root)
		closeErr := unix.Close(parent)
		if inspectErr != nil || closeErr != nil {
			return ErrConflict
		}
		if status != RuntimeStatusCreated && status != RuntimeStatusUnchanged {
			return ErrConflict
		}
	}
	return nil
}

func verifyDefaultUninstallCurrentLinkPrepared(plan InitialPlan, marker defaultUninstallMarker, publisher releasePublisherConfig) error {
	parent, name, err := openTransitionLinkParent(plan.Authority.Installation.CurrentReleaseLink, releaseTransitionConfig{publisher: publisher})
	if err != nil {
		return err
	}
	defer unix.Close(parent) //nolint:errcheck
	link, err := observeTransitionLink(parent, name, publisher.root)
	if err != nil {
		return err
	}
	if !link.exists {
		return nil
	}
	record := &setup.ReleaseRecord{Revision: marker.Current.Revision}
	relative, targetErr := canonicalTransitionTarget(plan.Authority.Installation, record.Revision)
	if targetErr != nil || !transitionTargetMatches(link.target, relative, transitionRecordAbsoluteTarget(plan.Authority.Installation, record), "", "") {
		return ErrConflict
	}
	return nil
}

func verifyDefaultUninstallMediaPrepared(ctx context.Context, plan InitialPlan, marker defaultUninstallMarker, config uninstallLinuxConfig) error {
	parent, name, err := openParent(plan.Authority.Installation.MediaStackRoot, applyConfig{anchor: config.publisher.anchor, owner: config.publisher.root}, false, parentContract{owner: config.publisher.root, mode: publishDirectoryMode})
	if err != nil {
		return normalizeError(err)
	}
	defer unix.Close(parent) //nolint:errcheck
	stage := defaultUninstallMediaStageName(marker)
	normal, err := defaultUninstallEntryExists(parent, name)
	if err != nil {
		return err
	}
	staged, err := defaultUninstallEntryExists(parent, stage)
	if err != nil {
		return err
	}
	if normal && staged {
		return ErrConflict
	}
	if !normal && !staged {
		return nil
	}
	target := name
	if staged {
		target = stage
	}
	fd, err := unix.Openat(parent, target, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return ErrUnsafe
	}
	entries, inspectErr := inspectDefaultUninstallTree(fd, config.publisher.root)
	closeErr := unix.Close(fd)
	if inspectErr != nil || closeErr != nil || !uninstallEntriesSubset(entries, marker.Media) {
		return ErrConflict
	}
	if normal { // Prove the immutable media implementation still matches before deletion begins.
		exact, err := inspectDefaultUninstallMedia(ctx, plan, config)
		if err != nil || !sameUninstallEntries(exact, marker.Media) {
			return ErrConflict
		}
	}
	return nil
}

func verifyDefaultUninstallCompleted(plan InitialPlan, state setup.ReleaseState, marker defaultUninstallMarker, config uninstallLinuxConfig) error {
	if plan.Authority.Installation.LocalAI {
		if config.localAIAbsent == nil || config.localAIAbsent() != nil {
			return ErrConflict
		}
	}
	if err := validateDefaultUninstallMarker(plan, marker); err != nil || marker.Phase != "completed" || state.Current == nil || state.Candidate != nil || marker.Current != uninstallBinding(transitionRecordBinding(state.Current)) {
		return ErrConflict
	}
	if err := inspectDefaultUninstallUnitsPrepared(plan, config.runtime); err != nil {
		return err
	}
	// All four units must be absent after completion; the prepared verifier
	// permits exact files, so inspect them explicitly here.
	rendered, err := RenderRuntimeFiles(plan)
	if err != nil {
		return err
	}
	artifacts, err := runtimeArtifacts(plan, rendered)
	if err != nil {
		return err
	}
	for _, artifact := range artifacts[1:] {
		parent, err := openRuntimeParent(artifact, config.runtime)
		if err != nil {
			return err
		}
		status, inspectErr := inspectRuntimeArtifact(parent, artifact, config.runtime.root)
		closeErr := unix.Close(parent)
		if inspectErr != nil || closeErr != nil || status != RuntimeStatusCreated {
			return ErrConflict
		}
	}
	if err := verifyDefaultUninstallCurrentLinkPrepared(plan, marker, config.publisher); err != nil {
		return err
	}
	parent, name, err := openTransitionLinkParent(plan.Authority.Installation.CurrentReleaseLink, releaseTransitionConfig{publisher: config.publisher})
	if err != nil {
		return err
	}
	link, linkErr := observeTransitionLink(parent, name, config.publisher.root)
	closeErr := unix.Close(parent)
	if linkErr != nil || closeErr != nil || link.exists {
		return ErrConflict
	}
	root, err := openDefaultUninstallDirectory(plan.Authority.Installation.ReleaseRoot, config.publisher, publishDirectoryMode)
	if err != nil {
		return err
	}
	names, namesErr := defaultUninstallDirectoryNames(root)
	closeErr = unix.Close(root)
	if namesErr != nil || closeErr != nil || len(names) != 0 {
		return ErrConflict
	}
	mediaParent, mediaName, err := openParent(plan.Authority.Installation.MediaStackRoot, applyConfig{anchor: config.publisher.anchor, owner: config.publisher.root}, false, parentContract{owner: config.publisher.root, mode: publishDirectoryMode})
	if err != nil {
		return normalizeError(err)
	}
	defer unix.Close(mediaParent) //nolint:errcheck
	for _, target := range []string{mediaName, defaultUninstallMediaStageName(marker)} {
		exists, err := defaultUninstallEntryExists(mediaParent, target)
		if err != nil || exists {
			return ErrConflict
		}
	}
	return nil
}
