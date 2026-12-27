package setupcheck

import (
	"context"
	"crypto/ed25519"
	"errors"
	"path/filepath"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/releasetrust"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

const fixedServiceIdentity = "nc-gallery"

// ReleaseTarget tells the inspector which state-bound artifact accompanies the
// supplied manifest. Auto selects current, or the sole initial candidate when
// no current release exists. Callers reconciling a candidate must name it
// explicitly; the inspector never guesses from a directory name.
type ReleaseTarget string

const (
	ReleaseTargetAuto      ReleaseTarget = "auto"
	ReleaseTargetCurrent   ReleaseTarget = "current"
	ReleaseTargetCandidate ReleaseTarget = "candidate"
)

// Input is already parsed and sealed authority plus the exact release envelope
// selected by the caller. Inspector validates those sealed values again using
// their marshaling APIs; it never parses loose input or reads setup state.
type Input struct {
	Installation      setup.InstallationDocument
	ReleaseState      setup.ReleaseState
	LocalRootManifest setup.LocalRootManifestDocument
	ReleaseManifest   setup.ReleaseManifest
	ReleaseSignature  []byte
	ReleaseTarget     ReleaseTarget
}

// Inspector combines sealed authority with one read-only Probe. It owns no
// persistent state and does not expose Probe failures in its report.
type Inspector struct {
	probe                   Probe
	trustKeys               map[string]ed25519.PublicKey
	localRootBackingChecker localRootBackingChecker
}

// localRootBackingChecker is a narrow test seam around the source package's
// canonical descriptor proof. It receives only sealed authority and a fixed
// installation-derived list of managed locations; it cannot browse paths or
// return host details to setup-check output.
type localRootBackingChecker func(setup.LocalRootManifestDocument, []string) error

// New constructs a read-only inspector. A nil probe is allowed so callers can
// still receive a complete, redacted blocked report during startup failures.
// Production trust is deliberately closed and contains only the committed
// disposable development public key; tests retain their separate private
// ephemeral-key seam below.
func New(probe Probe) Inspector {
	return newInspectorWithTrustKeys(probe, releasetrust.OfficialPublicKeys())
}

// newInspectorForTest is intentionally unexported: tests can inject an
// ephemeral public key without making release trust caller-controlled in the
// production API.
func newInspectorForTest(probe Probe, trustKeys map[string]ed25519.PublicKey) Inspector {
	return newInspectorWithTrustKeysAndLocalRoots(probe, trustKeys, func(setup.LocalRootManifestDocument, []string) error { return nil })
}

func newInspectorWithTrustKeys(probe Probe, trustKeys map[string]ed25519.PublicKey) Inspector {
	return newInspectorWithTrustKeysAndLocalRoots(probe, trustKeys, func(document setup.LocalRootManifestDocument, managedPaths []string) error {
		return source.ValidateLocalRootsFromSetupDocument(document, managedPaths...)
	})
}

func newInspectorWithTrustKeysAndLocalRoots(probe Probe, trustKeys map[string]ed25519.PublicKey, checker localRootBackingChecker) Inspector {
	return Inspector{probe: probe, trustKeys: cloneTrustKeys(trustKeys), localRootBackingChecker: checker}
}

func cloneTrustKeys(keys map[string]ed25519.PublicKey) map[string]ed25519.PublicKey {
	result := make(map[string]ed25519.PublicKey, len(keys))
	for keyID, key := range keys {
		result[keyID] = append(ed25519.PublicKey(nil), key...)
	}
	return result
}

// Inspect returns all core checks in deterministic order. No errors are
// returned because callers must be able to display the same bounded report for
// malformed observations and unexpected internal failures alike.
func (inspector Inspector) Inspect(input Input) Report {
	return inspector.InspectContext(context.Background(), input)
}

// InspectContext is the context-aware core inspection entry point. Context
// bounds the potentially large immutable release-tree verification; ordinary
// authority validation remains local, fixed-path, and bounded independently.
// A nil or cancelled context produces a redacted blocked release-tree check.
func (inspector Inspector) InspectContext(ctx context.Context, input Input) Report {
	report := newReport(input.Installation.Profile)
	installationValid := marshalInstallationValid(input.Installation)
	if installationValid {
		report.add(CheckInstallationDocument, StatusPass, "", RemediationNone)
	} else {
		report.add(CheckInstallationDocument, StatusFail, "", RemediationInspectState)
	}

	stateValid := marshalReleaseStateValid(input.ReleaseState)
	if stateValid {
		report.add(CheckReleaseState, StatusPass, "", RemediationNone)
	} else {
		report.add(CheckReleaseState, StatusFail, "", RemediationInspectState)
	}

	localRootsValid := marshalLocalRootsValid(input.LocalRootManifest)
	if localRootsValid {
		report.add(CheckLocalRootManifest, StatusPass, "", RemediationNone)
	} else {
		report.add(CheckLocalRootManifest, StatusFail, "", RemediationInspectState)
	}

	manifestValid := marshalReleaseManifestValid(input.ReleaseManifest)
	signatureValid := false
	if installationValid && manifestValid {
		signatureValid = setup.VerifyReleaseManifest(input.ReleaseManifest, input.ReleaseSignature, input.Installation.ReleaseTrustKeyID, inspector.trustKeys) == nil
	}
	if signatureValid {
		report.add(CheckReleaseSignature, StatusPass, "", RemediationNone)
	} else {
		report.add(CheckReleaseSignature, StatusFail, "", RemediationVerifyRelease)
	}

	selection, selectionOK := selectRelease(input.ReleaseState, input.ReleaseTarget)
	bindingValid := installationValid && stateValid && selectionOK && releaseBindingValid(selection, input.ReleaseManifest)
	if bindingValid {
		report.add(CheckReleaseBinding, StatusPass, "", RemediationNone)
	} else {
		report.add(CheckReleaseBinding, StatusFail, "", RemediationReconcileRelease)
	}

	inspector.inspectHost(&report, input.Installation, installationValid)
	inspector.inspectAccount(&report, input.Installation, installationValid)
	inspector.inspectPaths(&report, input.Installation, installationValid)
	inspector.inspectCurrentReleaseLink(&report, input.Installation, installationValid, input.ReleaseState, stateValid, selectionOK)
	inspector.inspectLocalRootBacking(&report, installationValid, input.Installation, localRootsValid, input.LocalRootManifest)
	inspector.inspectCandidate(&report, input.ReleaseState, stateValid)
	inspector.inspectReleaseTree(ctx, &report, input, installationValid && bindingValid && signatureValid, selection)
	report.finalize()
	return report
}

func marshalInstallationValid(document setup.InstallationDocument) bool {
	_, err := setup.MarshalInstallationDocument(document)
	return err == nil
}

func marshalReleaseStateValid(state setup.ReleaseState) bool {
	_, err := setup.MarshalReleaseState(state)
	return err == nil
}

func marshalLocalRootsValid(document setup.LocalRootManifestDocument) bool {
	_, err := setup.MarshalLocalRootManifestDocument(document)
	return err == nil
}

func marshalReleaseManifestValid(manifest setup.ReleaseManifest) bool {
	_, err := setup.MarshalReleaseManifest(manifest)
	return err == nil
}

type selectedRelease struct {
	revision       string
	manifestSHA256 string
	schemaMin      uint32
	schemaMax      uint32
	candidate      bool
}

func selectRelease(state setup.ReleaseState, target ReleaseTarget) (selectedRelease, bool) {
	if target == "" {
		target = ReleaseTargetAuto
	}
	switch target {
	case ReleaseTargetAuto:
		if state.Current != nil {
			return selectedCurrent(state.Current), true
		}
		if state.Candidate != nil {
			return selectedCandidate(state.Candidate), true
		}
	case ReleaseTargetCurrent:
		if state.Current != nil {
			return selectedCurrent(state.Current), true
		}
	case ReleaseTargetCandidate:
		if state.Candidate != nil {
			return selectedCandidate(state.Candidate), true
		}
	}
	return selectedRelease{}, false
}

func selectedCurrent(record *setup.ReleaseRecord) selectedRelease {
	return selectedRelease{revision: record.Revision, manifestSHA256: record.ManifestSHA256, schemaMin: record.SchemaMin, schemaMax: record.SchemaMax}
}

func selectedCandidate(record *setup.CandidateRelease) selectedRelease {
	return selectedRelease{revision: record.Revision, manifestSHA256: record.ManifestSHA256, schemaMin: record.SchemaMin, schemaMax: record.SchemaMax, candidate: true}
}

func releaseBindingValid(record selectedRelease, manifest setup.ReleaseManifest) bool {
	digest, err := setup.ReleaseManifestDigest(manifest)
	return err == nil && record.revision == manifest.Revision && record.manifestSHA256 == digest &&
		record.schemaMin == manifest.SchemaMin && record.schemaMax == manifest.SchemaMax
}

func (inspector Inspector) inspectHost(report *Report, document setup.InstallationDocument, installationValid bool) {
	if !installationValid || inspector.probe == nil {
		report.add(CheckRuntime, StatusBlocked, "", RemediationRetryInspection)
		report.add(CheckOperatingSystem, StatusBlocked, "", RemediationRetryInspection)
		report.add(CheckPID1, StatusBlocked, "", RemediationRetryInspection)
		report.add(CheckProfile, StatusBlocked, "", RemediationRetryInspection)
		return
	}
	host, err := inspector.probe.Host()
	if err != nil {
		report.add(CheckRuntime, StatusBlocked, "", RemediationRetryInspection)
		report.add(CheckOperatingSystem, StatusBlocked, "", RemediationRetryInspection)
		report.add(CheckPID1, StatusBlocked, "", RemediationRetryInspection)
		report.add(CheckProfile, StatusBlocked, "", RemediationRetryInspection)
		return
	}
	if host.GOOS == "linux" && host.GOARCH == "amd64" {
		report.add(CheckRuntime, StatusPass, "", RemediationNone)
	} else {
		report.add(CheckRuntime, StatusFail, "", RemediationUseSupportedHost)
	}
	if host.Ubuntu2404 {
		report.add(CheckOperatingSystem, StatusPass, "", RemediationNone)
	} else {
		report.add(CheckOperatingSystem, StatusFail, "", RemediationUseSupportedHost)
	}
	if host.PID1Systemd {
		report.add(CheckPID1, StatusPass, "", RemediationNone)
	} else {
		report.add(CheckPID1, StatusFail, "", RemediationConfigureSystemd)
	}
	profileMatches := (document.Profile == setup.ProfileUbuntu2404 && host.Platform == PlatformNative) ||
		(document.Profile == setup.ProfileWSL2 && host.Platform == PlatformWSL2)
	if profileMatches {
		report.add(CheckProfile, StatusPass, "", RemediationNone)
	} else {
		report.add(CheckProfile, StatusFail, "", RemediationUseSupportedHost)
	}
}

func (inspector Inspector) inspectAccount(report *Report, document setup.InstallationDocument, installationValid bool) {
	if !installationValid || inspector.probe == nil {
		report.add(CheckServiceAccount, StatusBlocked, "", RemediationRetryInspection)
		return
	}
	account, err := inspector.probe.ServiceAccount(fixedServiceIdentity)
	if err != nil {
		report.add(CheckServiceAccount, StatusBlocked, "", RemediationRetryInspection)
		return
	}
	if document.ServiceUser == fixedServiceIdentity && document.ServiceGroup == fixedServiceIdentity && account.Exists &&
		account.UID > 0 && account.GID > 0 && account.NoLoginShell && account.NoOrdinaryHome {
		report.add(CheckServiceAccount, StatusPass, "", RemediationNone)
		return
	}
	report.add(CheckServiceAccount, StatusFail, "", RemediationFixServiceAccount)
}

type pathExpectation struct {
	code              CheckCode
	path              string
	kind              NodeKind
	owner             pathOwner
	mode              uint32
	dataFilesystem    bool
	releaseFilesystem bool
}

type pathOwner uint8

const (
	ownerRoot pathOwner = iota
	ownerService
	ownerRootServiceGroup
)

func (inspector Inspector) inspectPaths(report *Report, document setup.InstallationDocument, installationValid bool) {
	if !installationValid || inspector.probe == nil {
		for _, expectation := range pathExpectations(document) {
			report.add(expectation.code, StatusBlocked, "", RemediationRetryInspection)
		}
		report.add(CheckDataFilesystem, StatusBlocked, "", RemediationRetryInspection)
		report.add(CheckDataTopology, StatusBlocked, "", RemediationRetryInspection)
		report.add(CheckReleaseFilesystem, StatusBlocked, "", RemediationRetryInspection)
		return
	}
	account, accountErr := inspector.probe.ServiceAccount(fixedServiceIdentity)
	dataFilesystemBlocked := false
	dataFilesystemUnsupported := false
	releaseFilesystemBlocked := false
	releaseFilesystemUnsupported := false
	dataMounts := make(map[CheckCode]PathObservation, 6)
	dataObserved := make(map[CheckCode]bool, 6)
	observations := make(map[CheckCode]PathObservation, len(pathExpectations(document)))
	observed := make(map[CheckCode]bool, len(pathExpectations(document)))
	expectations := pathExpectations(document)
	for _, expectation := range expectations {
		observation, err := inspector.probe.Path(expectation.path)
		if err == nil {
			observations[expectation.code], observed[expectation.code] = observation, true
		}
	}
	aliases, identityUnavailable := protectedDirectoryAliases(expectations, observations, observed)
	for _, expectation := range expectations {
		observation, found := observations[expectation.code]
		_, observationSeen := observed[expectation.code]
		if !found || !observationSeen {
			report.add(expectation.code, StatusBlocked, "", RemediationRetryInspection)
			if expectation.dataFilesystem {
				dataFilesystemBlocked = true
			}
			if expectation.releaseFilesystem {
				releaseFilesystemBlocked = true
			}
			continue
		}
		if !observation.Exists {
			report.add(expectation.code, StatusFail, "", RemediationFixPathMetadata)
			if expectation.dataFilesystem {
				dataFilesystemBlocked = true
			}
			if expectation.releaseFilesystem {
				releaseFilesystemBlocked = true
			}
			continue
		}
		if expectation.dataFilesystem {
			dataMounts[expectation.code], dataObserved[expectation.code] = observation, true
			switch {
			case observation.Filesystem == FilesystemUnknown:
				dataFilesystemBlocked = true
			case !supportedLocalFilesystem(document.Profile, observation.Filesystem):
				dataFilesystemUnsupported = true
			}
		}
		if expectation.releaseFilesystem {
			switch {
			case observation.Filesystem == FilesystemUnknown:
				releaseFilesystemBlocked = true
			case !supportedLocalFilesystem(document.Profile, observation.Filesystem):
				releaseFilesystemUnsupported = true
			}
		}
		pathStatus := pathStatus(observation, expectation, account, accountErr)
		if identityUnavailable[expectation.code] && observation.Exists && expectation.kind == NodeDirectory {
			pathStatus = StatusBlocked
		}
		if aliases[expectation.code] && observation.Exists && expectation.kind == NodeDirectory {
			pathStatus = StatusFail
		}
		if pathStatus == StatusBlocked {
			report.add(expectation.code, StatusBlocked, "", RemediationRetryInspection)
			continue
		}
		if pathStatus == StatusFail {
			report.add(expectation.code, StatusFail, "", RemediationFixPathMetadata)
			continue
		}
		report.add(expectation.code, StatusPass, "", RemediationNone)
	}
	if dataFilesystemUnsupported {
		report.add(CheckDataFilesystem, StatusFail, "", RemediationUseSupportedStorage)
	} else if dataFilesystemBlocked {
		report.add(CheckDataFilesystem, StatusBlocked, "", RemediationRetryInspection)
	} else {
		report.add(CheckDataFilesystem, StatusPass, "", RemediationNone)
	}
	inspector.inspectDataTopology(report, dataMounts, dataObserved)
	if releaseFilesystemUnsupported {
		report.add(CheckReleaseFilesystem, StatusFail, "", RemediationUseSupportedStorage)
	} else if releaseFilesystemBlocked {
		report.add(CheckReleaseFilesystem, StatusBlocked, "", RemediationRetryInspection)
	} else {
		report.add(CheckReleaseFilesystem, StatusPass, "", RemediationNone)
	}
}

type protectedDirectoryIdentity struct {
	device uint64
	inode  uint64
}

// protectedDirectoryAliases compares observed protected directory descriptors
// and their descriptor-bound backing paths. A lexical parent/child declaration
// is normal; equal objects and backing subtree overlap between lexically
// disjoint declarations are not. All identities remain internal.
func protectedDirectoryAliases(expectations []pathExpectation, observations map[CheckCode]PathObservation, observed map[CheckCode]bool) (map[CheckCode]bool, map[CheckCode]bool) {
	aliases := make(map[CheckCode]bool)
	unavailable := make(map[CheckCode]bool)
	first := make(map[protectedDirectoryIdentity]CheckCode)
	directories := make([]pathExpectation, 0, len(expectations))
	for _, expectation := range expectations {
		if expectation.kind != NodeDirectory || !observed[expectation.code] {
			continue
		}
		observation := observations[expectation.code]
		if !observation.Exists {
			continue
		}
		if !observation.DeviceKnown || observation.Device == 0 || observation.Inode == 0 {
			unavailable[expectation.code] = true
		} else {
			identity := protectedDirectoryIdentity{device: observation.Device, inode: observation.Inode}
			if previous, found := first[identity]; found {
				aliases[previous], aliases[expectation.code] = true, true
			} else {
				first[identity] = expectation.code
			}
		}
		if !observation.BackingKnown || observation.BackingDevice == 0 || observation.BackingPath == "" {
			unavailable[expectation.code] = true
		}
		directories = append(directories, expectation)
	}
	for firstIndex, firstExpectation := range directories {
		firstObservation := observations[firstExpectation.code]
		for secondIndex := firstIndex + 1; secondIndex < len(directories); secondIndex++ {
			secondExpectation := directories[secondIndex]
			if protectedPathContains(firstExpectation.path, secondExpectation.path) || protectedPathContains(secondExpectation.path, firstExpectation.path) {
				continue
			}
			secondObservation := observations[secondExpectation.code]
			if !firstObservation.BackingKnown || !secondObservation.BackingKnown || firstObservation.BackingDevice == 0 || secondObservation.BackingDevice == 0 {
				unavailable[firstExpectation.code], unavailable[secondExpectation.code] = true, true
				continue
			}
			if firstObservation.BackingDevice == secondObservation.BackingDevice && protectedBackingPathsOverlap(firstObservation.BackingPath, secondObservation.BackingPath) {
				aliases[firstExpectation.code], aliases[secondExpectation.code] = true, true
			}
		}
	}
	return aliases, unavailable
}

func protectedPathContains(parent, candidate string) bool {
	parent, candidate = filepath.Clean(parent), filepath.Clean(candidate)
	if !filepath.IsAbs(parent) || !filepath.IsAbs(candidate) {
		return false
	}
	relative, err := filepath.Rel(parent, candidate)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func protectedBackingPathsOverlap(first, second string) bool {
	return protectedPathContains(first, second) || protectedPathContains(second, first)
}

func pathExpectations(document setup.InstallationDocument) []pathExpectation {
	return []pathExpectation{
		{CheckReleaseRoot, document.ReleaseRoot, NodeDirectory, ownerRoot, 0o755, false, true},
		{CheckMediaStackRoot, document.MediaStackRoot, NodeDirectory, ownerRoot, 0o755, false, true},
		{CheckUnitDirectory, document.UnitDirectory, NodeDirectory, ownerRoot, 0o755, false, false},
		{CheckDataRoot, document.DataRoot, NodeDirectory, ownerRootServiceGroup, 0o750, true, false},
		{CheckManagedOriginals, document.ManagedOriginalsRoot, NodeDirectory, ownerService, 0o750, true, false},
		{CheckDerivatives, document.DerivativesRoot, NodeDirectory, ownerService, 0o750, true, false},
		{CheckStaging, document.StagingRoot, NodeDirectory, ownerService, 0o750, true, false},
		{CheckQuarantine, document.QuarantineRoot, NodeDirectory, ownerService, 0o750, true, false},
		{CheckBackupRoot, document.BackupRoot, NodeDirectory, ownerRoot, 0o700, true, false},
		{CheckRecoveryDirectory, document.RecoveryDirectory, NodeDirectory, ownerRoot, 0o700, false, false},
		{CheckReleaseStateFile, document.ReleaseStateFile, NodeFile, ownerRoot, 0o600, false, false},
		{CheckLocalRootManifestFile, document.LocalRootManifestFile, NodeFile, ownerRoot, 0o600, false, false},
		{CheckEnvironmentFile, document.EnvironmentFile, NodeFile, ownerRoot, 0o600, false, false},
		{CheckActiveKeyFile, document.ActiveKeyFile, NodeFile, ownerService, 0o600, false, false},
		{CheckPreviousKeyManifest, document.PreviousKeyManifestFile, NodeFile, ownerService, 0o600, false, false},
	}
}

func (inspector Inspector) inspectCurrentReleaseLink(report *Report, document setup.InstallationDocument, installationValid bool, state setup.ReleaseState, stateValid bool, selectionOK bool) {
	if !installationValid || !stateValid || !selectionOK || inspector.probe == nil {
		report.add(CheckCurrentReleaseLink, StatusBlocked, "", RemediationRetryInspection)
		return
	}
	revision, required := activeLinkRevision(state)
	if !required {
		report.add(CheckCurrentReleaseLink, StatusNotApplicable, "", RemediationNone)
		return
	}
	expectedAbsolute := filepath.Join(document.ReleaseRoot, revision)
	expectedRelative, err := filepath.Rel(filepath.Dir(document.CurrentReleaseLink), expectedAbsolute)
	if err != nil || expectedRelative == "." || filepath.IsAbs(expectedRelative) {
		report.add(CheckCurrentReleaseLink, StatusBlocked, "", RemediationRetryInspection)
		return
	}
	observation, err := inspector.probe.ReleaseLink(document.CurrentReleaseLink)
	if err != nil {
		report.add(CheckCurrentReleaseLink, StatusBlocked, "", RemediationRetryInspection)
		return
	}
	if !observation.Exists || !observation.AncestorsSafe || !observation.IsSymlink || observation.UID != 0 || observation.GID != 0 || observation.Inode == 0 ||
		(observation.Target != expectedAbsolute && observation.Target != expectedRelative) {
		report.add(CheckCurrentReleaseLink, StatusFail, "", RemediationReconcileRelease)
		return
	}
	report.add(CheckCurrentReleaseLink, StatusPass, "", RemediationNone)
}

func activeLinkRevision(state setup.ReleaseState) (string, bool) {
	if state.Candidate != nil {
		switch state.Candidate.Phase {
		case setup.CandidatePhasePrepared:
			if state.Current == nil {
				return "", false
			}
			return state.Current.Revision, true
		case setup.CandidatePhaseSwitched, setup.CandidatePhaseReady:
			return state.Candidate.Revision, true
		default:
			return "", false
		}
	}
	if state.Current == nil {
		return "", false
	}
	return state.Current.Revision, true
}

func pathStatus(observation PathObservation, expectation pathExpectation, account AccountObservation, accountErr error) Status {
	if !observation.AncestorsSafe {
		return StatusFail
	}
	// The service-owned contract cannot be evaluated at all without the fixed
	// account's IDs. Preserve that distinction from an observed metadata drift;
	// root-owned paths need no account lookup and remain independently useful.
	if expectation.owner != ownerRoot && accountErr != nil {
		return StatusBlocked
	}
	if observation.Kind != expectation.kind || observation.Mode != expectation.mode {
		return StatusFail
	}
	switch expectation.owner {
	case ownerRoot:
		if observation.UID == 0 && observation.GID == 0 {
			return StatusPass
		}
		return StatusFail
	case ownerService:
		if accountErr != nil {
			return StatusBlocked
		}
		if account.Exists && observation.UID == account.UID && observation.GID == account.GID {
			return StatusPass
		}
		return StatusFail
	case ownerRootServiceGroup:
		if accountErr != nil {
			return StatusBlocked
		}
		if account.Exists && observation.UID == 0 && observation.GID == account.GID {
			return StatusPass
		}
		return StatusFail
	default:
		return StatusFail
	}
}

func supportedLocalFilesystem(profile setup.Profile, filesystem Filesystem) bool {
	if profile == setup.ProfileWSL2 {
		return filesystem == FilesystemExt4
	}
	return filesystem == FilesystemExt4 || filesystem == FilesystemXFS || filesystem == FilesystemBtrfs
}

func (inspector Inspector) inspectDataTopology(report *Report, observations map[CheckCode]PathObservation, observed map[CheckCode]bool) {
	// Setup's sealed document already proves the lexical child relationships.
	// This check adds only the mount-identity claim that lexical paths cannot
	// establish, including BackupRoot by the accepted supported profile.
	codes := []CheckCode{CheckDataRoot, CheckManagedOriginals, CheckDerivatives, CheckStaging, CheckQuarantine, CheckBackupRoot}
	for _, code := range codes {
		observation, found := observations[code]
		if !found || !observed[code] || !observation.Exists || !observation.MountIDKnown {
			report.add(CheckDataTopology, StatusBlocked, "", RemediationRetryInspection)
			return
		}
	}
	root := observations[CheckDataRoot]
	for _, code := range codes[1:] {
		if observations[code].MountID != root.MountID {
			report.add(CheckDataTopology, StatusFail, "", RemediationFixPathMetadata)
			return
		}
	}
	report.add(CheckDataTopology, StatusPass, "", RemediationNone)
}

func (inspector Inspector) inspectLocalRootBacking(report *Report, installationValid bool, installation setup.InstallationDocument, manifestValid bool, document setup.LocalRootManifestDocument) {
	if !manifestValid || len(document.Roots) == 0 {
		if manifestValid {
			report.add(CheckLocalRootBacking, StatusNotApplicable, "", RemediationNone)
		} else {
			report.add(CheckLocalRootBacking, StatusBlocked, "", RemediationInspectState)
		}
		return
	}
	if !installationValid || inspector.localRootBackingChecker == nil {
		report.add(CheckLocalRootBacking, StatusBlocked, "", RemediationRetryInspection)
		return
	}
	if err := inspector.localRootBackingChecker(document, localRootManagedPaths(installation)); err == nil {
		report.add(CheckLocalRootBacking, StatusPass, "", RemediationNone)
	} else if errors.Is(err, source.ErrLocalUnsafe) || errors.Is(err, source.ErrLocalPath) || errors.Is(err, source.ErrNotFound) {
		report.add(CheckLocalRootBacking, StatusFail, "", RemediationValidateLocalBacking)
	} else {
		// Source implementation errors and unavailable backing observations are
		// deliberately indistinguishable here. The report must not reveal the
		// root, mount, descriptor, or filesystem detail that produced them.
		report.add(CheckLocalRootBacking, StatusBlocked, "", RemediationRetryInspection)
	}
}

// localRootManagedPaths is the ordered, de-duplicated protected directory set
// fixed by the supported Phase 1B profile. File authorities contribute their
// containing directories; passing an arbitrary filename to the source layer
// would add no protection and could disclose it. A later same-host source
// selection must append its explicitly operator-declared private store; setup
// never discovers a Nextcloud data directory.
func localRootManagedPaths(document setup.InstallationDocument) []string {
	values := []string{
		"/etc/carlina-gallery",
		"/var/lib/postgresql/16/main",
		document.ReleaseRoot,
		document.MediaStackRoot,
		document.UnitDirectory,
		document.DataRoot,
		document.ManagedOriginalsRoot,
		document.DerivativesRoot,
		document.StagingRoot,
		document.QuarantineRoot,
		document.BackupRoot,
		document.RecoveryDirectory,
		filepath.Dir(document.ReleaseStateFile),
		filepath.Dir(document.LocalRootManifestFile),
		filepath.Dir(document.EnvironmentFile),
		filepath.Dir(document.ActiveKeyFile),
		filepath.Dir(document.PreviousKeyManifestFile),
		filepath.Dir(document.CurrentReleaseLink),
	}
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		value = filepath.Clean(value)
		if value == "." {
			continue
		}
		if _, found := seen[value]; found {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}

func (inspector Inspector) inspectCandidate(report *Report, state setup.ReleaseState, stateValid bool) {
	if !stateValid || state.Candidate == nil {
		report.add(CheckReleaseCandidate, StatusNotApplicable, "", RemediationNone)
		return
	}
	report.add(CheckReleaseCandidate, StatusBlocked, "", RemediationReconcileRelease)
}

func (inspector Inspector) inspectReleaseTree(ctx context.Context, report *Report, input Input, eligible bool, selection selectedRelease) {
	if ctx == nil || ctx.Err() != nil || !eligible || inspector.probe == nil || selection.revision == "" {
		report.add(CheckReleaseTree, StatusBlocked, "", RemediationVerifyRelease)
		return
	}
	manifestBytes, err := setup.MarshalReleaseManifest(input.ReleaseManifest)
	if err != nil {
		report.add(CheckReleaseTree, StatusBlocked, "", RemediationVerifyRelease)
		return
	}
	// Revision has already passed setup's sealed-state validation, so Join
	// cannot turn the configured release root into an arbitrary path.
	root := filepath.Join(input.Installation.ReleaseRoot, selection.revision)
	observation, err := inspector.probe.ReleaseTree(ctx, root, manifestBytes, input.ReleaseSignature, input.ReleaseManifest)
	if err != nil || ctx.Err() != nil {
		report.add(CheckReleaseTree, StatusBlocked, "", RemediationRetryInspection)
		return
	}
	if observation.Valid {
		report.add(CheckReleaseTree, StatusPass, "", RemediationNone)
		return
	}
	report.add(CheckReleaseTree, StatusFail, "", RemediationVerifyRelease)
}
