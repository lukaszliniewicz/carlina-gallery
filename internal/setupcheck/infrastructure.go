package setupcheck

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimecontract"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

// InfrastructureReportVersion versions the standalone, redacted
// infrastructure-observation contract. It is deliberately separate from the
// core Report until setup command composition has a single state loader.
const InfrastructureReportVersion = 4

// InfrastructureCheckCode is the closed code set for read-only Ubuntu
// infrastructure observations.
type InfrastructureCheckCode string

const (
	InfrastructureCheckAuthority            InfrastructureCheckCode = "infrastructure_authority"
	InfrastructureCheckPackages             InfrastructureCheckCode = "ubuntu_packages"
	InfrastructureCheckICCProfile           InfrastructureCheckCode = "srgb_icc_profile"
	InfrastructureCheckPostgresCluster      InfrastructureCheckCode = "postgres_cluster_16_main"
	InfrastructureCheckPostgresUnit         InfrastructureCheckCode = "postgres_cluster_unit"
	InfrastructureCheckUnitFiles            InfrastructureCheckCode = "carlina_unit_files"
	InfrastructureCheckUnitVerify           InfrastructureCheckCode = "carlina_unit_verify"
	InfrastructureCheckUnitState            InfrastructureCheckCode = "carlina_unit_state"
	InfrastructureCheckSourceWorkerState    InfrastructureCheckCode = "carlina_source_worker_lifecycle"
	InfrastructureCheckMediaWorkerLifecycle InfrastructureCheckCode = "media_worker_lifecycle"
	InfrastructureCheckEnvironmentContent   InfrastructureCheckCode = "carlina_environment_content_identity"
	InfrastructureCheckUnitContent          InfrastructureCheckCode = "carlina_unit_content_identity"
	InfrastructureCheckOptionalUnits        InfrastructureCheckCode = "optional_units"
)

var infrastructureCheckOrder = []InfrastructureCheckCode{
	InfrastructureCheckAuthority,
	InfrastructureCheckPackages,
	InfrastructureCheckICCProfile,
	InfrastructureCheckPostgresCluster,
	InfrastructureCheckPostgresUnit,
	InfrastructureCheckUnitFiles,
	InfrastructureCheckUnitVerify,
	InfrastructureCheckUnitState,
	InfrastructureCheckSourceWorkerState,
	InfrastructureCheckMediaWorkerLifecycle,
	InfrastructureCheckEnvironmentContent,
	InfrastructureCheckUnitContent,
	InfrastructureCheckOptionalUnits,
}

// InfrastructureFact is a closed, safe-to-display observation category.
type InfrastructureFact string

const (
	InfrastructureFactObserved            InfrastructureFact = "observed_match"
	InfrastructureFactUbuntuCompatibility InfrastructureFact = "ubuntu_noble_compatibility_source"
	InfrastructureFactIncomplete          InfrastructureFact = "observation_incomplete"
	InfrastructureFactOperatorAction      InfrastructureFact = "require_operator_action"
	InfrastructureFactAuthorityInvalid    InfrastructureFact = "authority_invalid"
	InfrastructureFactOutsideBaseline     InfrastructureFact = "outside_baseline"
)

// InfrastructureCheck is a closed observation. It never contains command
// output, command errors, package versions, unit paths, or source URLs.
type InfrastructureCheck struct {
	Code   InfrastructureCheckCode `json:"code"`
	Status Status                  `json:"status"`
	Fact   InfrastructureFact      `json:"fact"`
}

// InfrastructureReport is the deterministic, redacted result of the
// package/cluster/systemd observer slice. It does not yet compose into Report.
// There is deliberately no JSON or human writer in this slice: direct
// json.Marshal use is not a supported public serialization contract, and the
// later setup state-loader/composer must own that projection.
type InfrastructureReport struct {
	Version   int                   `json:"version"`
	Supported bool                  `json:"supported"`
	Checks    []InfrastructureCheck `json:"checks"`
}

// MediaRuntimeAuthorityState is the only media-runtime authority fact that
// setup infrastructure inspection may consume. It intentionally excludes the
// profile, activation generation, digest, limits, and any database error.
type MediaRuntimeAuthorityState string

const (
	MediaRuntimeAuthorityActive   MediaRuntimeAuthorityState = "active"
	MediaRuntimeAuthorityInactive MediaRuntimeAuthorityState = "inactive"
	MediaRuntimeAuthorityBlocked  MediaRuntimeAuthorityState = "blocked"
)

// MediaRuntimeAuthorityObserver is the cycle-safe seam between the command's
// protected child probe and this package's systemd inspection. Implementations
// must return only one of the three closed states; unknown values are blocked.
type MediaRuntimeAuthorityObserver interface {
	ObserveMediaRuntimeAuthority(context.Context) MediaRuntimeAuthorityState
}

// MediaRuntimeAuthorityObserverFunc adapts a bounded command-side probe to
// the setupcheck-owned interface without importing cmd/galleryd here.
type MediaRuntimeAuthorityObserverFunc func(context.Context) MediaRuntimeAuthorityState

func (observer MediaRuntimeAuthorityObserverFunc) ObserveMediaRuntimeAuthority(ctx context.Context) MediaRuntimeAuthorityState {
	if observer == nil {
		return MediaRuntimeAuthorityBlocked
	}
	return observer(ctx)
}

func newInfrastructureReport() InfrastructureReport {
	return InfrastructureReport{Version: InfrastructureReportVersion, Checks: make([]InfrastructureCheck, 0, len(infrastructureCheckOrder))}
}

func (report *InfrastructureReport) add(code InfrastructureCheckCode, status Status, fact InfrastructureFact) {
	if report == nil {
		return
	}
	report.Checks = append(report.Checks, InfrastructureCheck{Code: code, Status: status, Fact: fact})
}

func (report *InfrastructureReport) finalize() {
	if report == nil {
		return
	}
	report.Supported = true
	for _, check := range report.Checks {
		if check.Status != StatusPass && check.Status != StatusNotApplicable {
			report.Supported = false
			return
		}
	}
}

const infrastructureCommandTimeout = 30 * time.Second
const maxInfrastructureCommandOutput = 1 << 20

type infrastructureRequestKind uint8

const (
	infrastructureDPKGQuery infrastructureRequestKind = iota + 1
	infrastructureAPTPackagePolicy
	infrastructureAPTGlobalPolicy
	infrastructurePGClusters
	infrastructureSystemctlShow
	infrastructureSystemdAnalyzeVerify
)

// infrastructureRequest is intentionally private and closed. The production
// runner converts only these requests to fixed absolute command arrays.
type infrastructureRequest struct {
	kind      infrastructureRequestKind
	packageID string
	unit      string
	unitPaths []string
}

type infrastructureRunner interface {
	run(context.Context, infrastructureRequest) ([]byte, error)
}

var errInfrastructurePackageAbsent = errors.New("infrastructure package absent")

type infrastructureInvocationOutcome uint8

const (
	infrastructureInvocationPassed infrastructureInvocationOutcome = iota + 1
	infrastructureInvocationPackageAbsent
	infrastructureInvocationBlocked
)

type unitFileObserver interface {
	inspectUnitFile(string) (bool, error)
	inspectRuntimeContent(path string, expected []byte, mode uint32) (bool, error)
	inspectSystemICCProfile() (bool, error)
}

// InfrastructureInspector has intentionally closed adapters: a command
// runner, a nofollow fixed-runtime-file observer, and the media-runtime
// authority seam. Production construction is platform-specific; tests use the
// private constructor below.
type InfrastructureInspector struct {
	runner                infrastructureRunner
	unitFiles             unitFileObserver
	mediaRuntimeAuthority MediaRuntimeAuthorityObserver
}

func newInfrastructureInspectorForTest(runner infrastructureRunner, unitFiles unitFileObserver) InfrastructureInspector {
	return InfrastructureInspector{
		runner: runner, unitFiles: unitFiles,
		mediaRuntimeAuthority: MediaRuntimeAuthorityObserverFunc(func(context.Context) MediaRuntimeAuthorityState {
			return MediaRuntimeAuthorityActive
		}),
	}
}

func newInfrastructureInspectorForTestWithMediaRuntimeAuthority(
	runner infrastructureRunner,
	unitFiles unitFileObserver,
	authority MediaRuntimeAuthorityObserver,
) InfrastructureInspector {
	return InfrastructureInspector{runner: runner, unitFiles: unitFiles, mediaRuntimeAuthority: authority}
}

// WithMediaRuntimeAuthority returns an inspector using the supplied closed
// media-runtime observation. A nil observer remains fail-closed.
func (inspector InfrastructureInspector) WithMediaRuntimeAuthority(authority MediaRuntimeAuthorityObserver) InfrastructureInspector {
	inspector.mediaRuntimeAuthority = authority
	return inspector
}

// InspectInfrastructure runs read-only package, PostgreSQL, and fixed runtime
// file observations for the same selected release input the core inspector
// checks. The environment and unit content checks independently render their
// expected bytes from sealed local authority; the core report separately proves
// the manifest signature, release-state binding, and complete payload tree.
// Nil, command failures, parse errors, truncated output, and timeouts produce
// redacted blocked checks.
func (inspector InfrastructureInspector) InspectInfrastructure(ctx context.Context, input Input) InfrastructureReport {
	document := input.Installation
	report := newInfrastructureReport()
	if !marshalInstallationValid(document) {
		report.add(InfrastructureCheckAuthority, StatusFail, InfrastructureFactAuthorityInvalid)
		for _, code := range infrastructureCheckOrder[1:] {
			if code == InfrastructureCheckOptionalUnits {
				report.add(code, StatusNotApplicable, InfrastructureFactOutsideBaseline)
			} else if code == InfrastructureCheckSourceWorkerState || code == InfrastructureCheckMediaWorkerLifecycle {
				report.add(code, StatusBlocked, InfrastructureFactIncomplete)
			} else {
				report.add(code, StatusBlocked, InfrastructureFactIncomplete)
			}
		}
		report.finalize()
		return report
	}
	report.add(InfrastructureCheckAuthority, StatusPass, InfrastructureFactObserved)
	if ctx == nil || inspector.runner == nil || inspector.unitFiles == nil {
		for _, code := range infrastructureCheckOrder[1:] {
			if code == InfrastructureCheckOptionalUnits {
				report.add(code, StatusNotApplicable, InfrastructureFactOutsideBaseline)
			} else if code == InfrastructureCheckSourceWorkerState || code == InfrastructureCheckMediaWorkerLifecycle {
				report.add(code, StatusBlocked, InfrastructureFactIncomplete)
			} else {
				report.add(code, StatusBlocked, InfrastructureFactIncomplete)
			}
		}
		report.finalize()
		return report
	}

	report.add(InfrastructureCheckPackages, inspector.inspectPackages(ctx), InfrastructureFactUbuntuCompatibility)
	report.add(InfrastructureCheckICCProfile, inspector.inspectICCProfile(), InfrastructureFactObserved)
	report.add(InfrastructureCheckPostgresCluster, inspector.inspectPostgresCluster(ctx), InfrastructureFactObserved)
	report.add(InfrastructureCheckPostgresUnit, inspector.inspectPostgresUnit(ctx), InfrastructureFactObserved)
	unitPaths, unitFilesStatus := inspector.inspectUnitFiles(document)
	report.add(InfrastructureCheckUnitFiles, unitFilesStatus, InfrastructureFactObserved)
	report.add(InfrastructureCheckUnitVerify, inspector.inspectUnitVerify(ctx, unitPaths, unitFilesStatus), InfrastructureFactObserved)
	unitState, sourceWorkerState, mediaWorkerState, effectiveIdentity := inspector.inspectUnitStates(ctx, document)
	report.add(InfrastructureCheckUnitState, unitState, InfrastructureFactObserved)
	report.add(InfrastructureCheckSourceWorkerState, sourceWorkerState, InfrastructureFactObserved)
	report.add(InfrastructureCheckMediaWorkerLifecycle, mediaWorkerState, InfrastructureFactObserved)
	environmentContent, unitContent := inspector.inspectRuntimeContent(input, unitFilesStatus)
	report.add(InfrastructureCheckEnvironmentContent, environmentContent, InfrastructureFactObserved)
	report.add(InfrastructureCheckUnitContent, combineInfrastructureStatus(unitContent, effectiveIdentity), InfrastructureFactObserved)
	report.add(InfrastructureCheckOptionalUnits, StatusNotApplicable, InfrastructureFactOutsideBaseline)
	for index := range report.Checks {
		if report.Checks[index].Status == StatusFail {
			report.Checks[index].Fact = InfrastructureFactOperatorAction
		} else if report.Checks[index].Status == StatusBlocked {
			report.Checks[index].Fact = InfrastructureFactIncomplete
		}
	}
	report.finalize()
	return report
}

func (inspector InfrastructureInspector) inspectICCProfile() Status {
	if inspector.unitFiles == nil {
		return StatusBlocked
	}
	valid, err := inspector.unitFiles.inspectSystemICCProfile()
	if err != nil {
		return StatusBlocked
	}
	if !valid {
		return StatusFail
	}
	return StatusPass
}

type infrastructurePackage struct {
	name      string
	component string
}

var infrastructurePackages = []infrastructurePackage{
	{name: "postgresql-16", component: "main"},
	{name: "postgresql-client-16", component: "main"},
	{name: "postgresql-16-pgvector", component: "universe"},
	{name: "postgresql-16-postgis-3", component: "universe"},
	{name: "postgresql-common", component: "main"},
	{name: "libjson-perl", component: "main"},
	{name: "systemd", component: "main"},
	{name: "adduser", component: "main"},
	{name: "ca-certificates", component: "main"},
	{name: "icc-profiles-free", component: "main"},
	// The remaining entries are the direct, host-side closure of
	// scripts/build-media-stack.sh: its fixed tools, archive readers and the
	// development modules for every enabled libvips feature. Transitive
	// libraries are intentionally not repeated here; apt resolves them from
	// these exact package authorities.
	{name: "bash", component: "main"},
	{name: "build-essential", component: "main"},
	{name: "binutils", component: "main"},
	{name: "curl", component: "main"},
	{name: "meson", component: "universe"},
	{name: "ninja-build", component: "universe"},
	{name: "pkg-config", component: "main"},
	{name: "python3", component: "main"},
	{name: "tar", component: "main"},
	{name: "dpkg", component: "main"},
	{name: "coreutils", component: "main"},
	{name: "findutils", component: "main"},
	{name: "grep", component: "main"},
	{name: "sed", component: "main"},
	{name: "mawk", component: "main"},
	{name: "gzip", component: "main"},
	{name: "xz-utils", component: "main"},
	{name: "libglib2.0-dev", component: "main"},
	{name: "libexpat1-dev", component: "main"},
	{name: "libbrotli-dev", component: "main"},
	{name: "libarchive-dev", component: "main"},
	{name: "libexif-dev", component: "main"},
	{name: "libheif-dev", component: "universe"},
	{name: "libhwy-dev", component: "universe"},
	{name: "libjpeg-dev", component: "main"},
	{name: "liblcms2-dev", component: "main"},
	{name: "libpng-dev", component: "main"},
	{name: "libtiff-dev", component: "main"},
	{name: "libwebp-dev", component: "main"},
	{name: "zlib1g-dev", component: "main"},
}

const infrastructureCorePackageCount = 9

var requiredCarlinaUnits = runtimecontract.UnitNames()

const postgresClusterUnit = "postgresql@16-main.service"

func (inspector InfrastructureInspector) inspectPackages(ctx context.Context) Status {
	globalOutput, globalOutcome := inspector.invoke(ctx, infrastructureRequest{kind: infrastructureAPTGlobalPolicy})
	if globalOutcome != infrastructureInvocationPassed {
		return StatusBlocked
	}
	globalSources, parsed := parseGlobalAPTPackagePolicy(globalOutput)
	if !parsed {
		return StatusBlocked
	}
	status := StatusPass
	for _, packageSpec := range infrastructurePackages {
		dpkgOutput, commandOutcome := inspector.invoke(ctx, infrastructureRequest{kind: infrastructureDPKGQuery, packageID: packageSpec.name})
		if commandOutcome == infrastructureInvocationPackageAbsent {
			status = combineInfrastructureStatus(status, StatusFail)
			continue
		}
		if commandOutcome != infrastructureInvocationPassed {
			status = combineInfrastructureStatus(status, StatusBlocked)
			continue
		}
		version, installed, parsed := parseDPKGInstalledVersion(dpkgOutput)
		if !parsed {
			status = combineInfrastructureStatus(status, StatusBlocked)
			continue
		}
		if !installed {
			status = combineInfrastructureStatus(status, StatusFail)
			continue
		}
		policyOutput, commandOutcome := inspector.invoke(ctx, infrastructureRequest{kind: infrastructureAPTPackagePolicy, packageID: packageSpec.name})
		if commandOutcome != infrastructureInvocationPassed {
			status = combineInfrastructureStatus(status, StatusBlocked)
			continue
		}
		sources, offered, parsed := parseInstalledAPTSources(policyOutput, packageSpec.name, version)
		if !parsed {
			status = combineInfrastructureStatus(status, StatusBlocked)
			continue
		}
		if !offered || len(sources) == 0 {
			status = combineInfrastructureStatus(status, StatusFail)
			continue
		}
		for _, source := range sources {
			release, found := globalSources[source.key]
			if !found || !compatibleUbuntuNobleSource(source, release, packageSpec.component) {
				status = combineInfrastructureStatus(status, StatusFail)
				break
			}
		}
	}
	return status
}

func (inspector InfrastructureInspector) inspectPostgresCluster(ctx context.Context) Status {
	output, outcome := inspector.invoke(ctx, infrastructureRequest{kind: infrastructurePGClusters})
	if outcome != infrastructureInvocationPassed {
		return StatusBlocked
	}
	matches, parsed := parsePostgres16MainCluster(output)
	if !parsed {
		return StatusBlocked
	}
	if !matches {
		return StatusFail
	}
	return StatusPass
}

func (inspector InfrastructureInspector) inspectPostgresUnit(ctx context.Context) Status {
	output, outcome := inspector.invoke(ctx, infrastructureRequest{kind: infrastructureSystemctlShow, unit: postgresClusterUnit})
	if outcome != infrastructureInvocationPassed {
		return StatusBlocked
	}
	show, parsed := parseSystemctlShow(output)
	if !parsed {
		return StatusBlocked
	}
	if !show.matchesState(true) {
		return StatusFail
	}
	return StatusPass
}

func (inspector InfrastructureInspector) inspectUnitFiles(document setup.InstallationDocument) ([]string, Status) {
	units, err := runtimecontract.UnitNamesFor(document)
	if err != nil {
		return nil, StatusBlocked
	}
	paths := make([]string, 0, len(units))
	status := StatusPass
	for _, unit := range units {
		path := filepath.Join(document.UnitDirectory, unit)
		paths = append(paths, path)
		matches, err := inspector.unitFiles.inspectUnitFile(path)
		if err != nil {
			status = combineInfrastructureStatus(status, StatusBlocked)
			continue
		}
		if !matches {
			status = combineInfrastructureStatus(status, StatusFail)
		}
	}
	return paths, status
}

func (inspector InfrastructureInspector) inspectUnitVerify(ctx context.Context, paths []string, unitFilesStatus Status) Status {
	if unitFilesStatus != StatusPass {
		return StatusBlocked
	}
	_, outcome := inspector.invoke(ctx, infrastructureRequest{kind: infrastructureSystemdAnalyzeVerify, unitPaths: append([]string(nil), paths...)})
	if outcome != infrastructureInvocationPassed {
		return StatusBlocked
	}
	return StatusPass
}

func (inspector InfrastructureInspector) inspectUnitStates(ctx context.Context, document setup.InstallationDocument) (Status, Status, Status, Status) {
	units, err := runtimecontract.UnitNamesFor(document)
	if err != nil {
		return StatusBlocked, StatusBlocked, StatusBlocked, StatusBlocked
	}
	stateStatus := StatusPass
	sourceStatus := StatusPass
	mediaStatus := StatusPass
	identityStatus := StatusPass
	mediaAuthority := MediaRuntimeAuthorityBlocked
	if inspector.mediaRuntimeAuthority != nil {
		mediaAuthority = inspector.mediaRuntimeAuthority.ObserveMediaRuntimeAuthority(ctx)
	}
	if !validMediaRuntimeAuthorityState(mediaAuthority) {
		mediaAuthority = MediaRuntimeAuthorityBlocked
	}
	for _, unit := range units {
		output, outcome := inspector.invoke(ctx, infrastructureRequest{kind: infrastructureSystemctlShow, unit: unit})
		if outcome != infrastructureInvocationPassed {
			if unit == runtimecontract.MediaWorkerUnitName {
				mediaStatus = combineInfrastructureStatus(mediaStatus, StatusBlocked)
			} else if initialLifecycleStateRequiredFor(document, unit) {
				stateStatus = combineInfrastructureStatus(stateStatus, StatusBlocked)
			}
			if unit == runtimecontract.SourceWorkerUnitName {
				sourceStatus = combineInfrastructureStatus(sourceStatus, StatusBlocked)
			}
			identityStatus = combineInfrastructureStatus(identityStatus, StatusBlocked)
			continue
		}
		show, parsed := parseSystemctlShow(output)
		if !parsed {
			if unit == runtimecontract.MediaWorkerUnitName {
				mediaStatus = combineInfrastructureStatus(mediaStatus, StatusBlocked)
			} else if initialLifecycleStateRequiredFor(document, unit) {
				stateStatus = combineInfrastructureStatus(stateStatus, StatusBlocked)
			}
			if unit == runtimecontract.SourceWorkerUnitName {
				sourceStatus = combineInfrastructureStatus(sourceStatus, StatusBlocked)
			}
			identityStatus = combineInfrastructureStatus(identityStatus, StatusBlocked)
			continue
		}
		switch {
		case unit == runtimecontract.MediaWorkerUnitName:
			mediaState := expectedMediaWorkerState(mediaAuthority, show)
			mediaStatus = combineInfrastructureStatus(mediaStatus, mediaState)
			stateStatus = combineInfrastructureStatus(stateStatus, mediaState)
		case initialLifecycleStateRequiredFor(document, unit) && !show.matchesState(false):
			stateStatus = combineInfrastructureStatus(stateStatus, StatusFail)
			if unit == runtimecontract.SourceWorkerUnitName {
				sourceStatus = combineInfrastructureStatus(sourceStatus, StatusFail)
			}
		}
		if !show.matchesCarlinaUnit(filepath.Join(document.UnitDirectory, unit)) {
			identityStatus = combineInfrastructureStatus(identityStatus, StatusFail)
		}
	}
	if !initialLifecycleStateRequiredFor(document, runtimecontract.SourceWorkerUnitName) {
		sourceStatus = StatusBlocked
	}
	return stateStatus, sourceStatus, mediaLifecycleStatus(mediaAuthority, mediaStatus), identityStatus
}

func validMediaRuntimeAuthorityState(state MediaRuntimeAuthorityState) bool {
	switch state {
	case MediaRuntimeAuthorityActive, MediaRuntimeAuthorityInactive, MediaRuntimeAuthorityBlocked:
		return true
	default:
		return false
	}
}

func expectedMediaWorkerState(authority MediaRuntimeAuthorityState, show systemctlShow) Status {
	switch authority {
	case MediaRuntimeAuthorityActive:
		if show.matchesState(false) {
			return StatusPass
		}
		return StatusFail
	case MediaRuntimeAuthorityInactive:
		if show.matchesInactiveState() {
			return StatusPass
		}
		return StatusFail
	default:
		return StatusBlocked
	}
}

func mediaLifecycleStatus(authority MediaRuntimeAuthorityState, status Status) Status {
	switch authority {
	case MediaRuntimeAuthorityInactive:
		return StatusNotApplicable
	case MediaRuntimeAuthorityActive:
		return status
	default:
		return StatusBlocked
	}
}

func initialLifecycleStateRequiredFor(document setup.InstallationDocument, unit string) bool {
	names, err := runtimecontract.InitialBaselineLifecycleUnitsFor(document)
	if err != nil {
		return false
	}
	for _, name := range names {
		if name == unit {
			return true
		}
	}
	return false
}

const maxCarlinaRuntimeFileBytes int64 = 1 << 20

// inspectRuntimeContent requires the signed release/runtime bridge, renders
// once from this host's sealed installation authority, and compares its exact
// environment and unit bytes through the protected fixed-file observer.
// Release payload does not carry plan-specific runtime files: the immutable
// binary/web tree is distributable while each installation binds its own paths.
func (inspector InfrastructureInspector) inspectRuntimeContent(input Input, unitFilesStatus Status) (Status, Status) {
	if !marshalInstallationValid(input.Installation) || !marshalReleaseManifestValid(input.ReleaseManifest) {
		return StatusBlocked, StatusBlocked
	}
	if input.ReleaseManifest.RuntimeContract != runtimecontract.ContractID || input.ReleaseManifest.MediaStackIdentity != runtimecontract.MediaStackIdentity {
		return StatusFail, StatusFail
	}
	selectedUnitNames, namesErr := runtimecontract.UnitNamesFor(input.Installation)
	rendered, err := runtimecontract.Render(input.Installation)
	if err != nil || namesErr != nil || len(rendered.Units) != len(selectedUnitNames) {
		return StatusBlocked, StatusBlocked
	}
	environmentStatus := StatusPass
	if len(rendered.Environment) == 0 || int64(len(rendered.Environment)) > maxCarlinaRuntimeFileBytes {
		environmentStatus = StatusFail
	} else {
		matches, err := inspector.unitFiles.inspectRuntimeContent(input.Installation.EnvironmentFile, rendered.Environment, 0o600)
		if err != nil {
			environmentStatus = StatusBlocked
		} else if !matches {
			environmentStatus = StatusFail
		}
	}
	if unitFilesStatus != StatusPass {
		return environmentStatus, StatusBlocked
	}
	status := StatusPass
	for index, unit := range rendered.Units {
		if unit.Name != selectedUnitNames[index] || len(unit.Contents) == 0 || int64(len(unit.Contents)) > maxCarlinaRuntimeFileBytes {
			status = combineInfrastructureStatus(status, StatusFail)
			continue
		}
		matches, err := inspector.unitFiles.inspectRuntimeContent(filepath.Join(input.Installation.UnitDirectory, unit.Name), unit.Contents, 0o644)
		if err != nil {
			status = combineInfrastructureStatus(status, StatusBlocked)
			continue
		}
		if !matches {
			status = combineInfrastructureStatus(status, StatusFail)
		}
	}
	return environmentStatus, status
}

func (inspector InfrastructureInspector) invoke(ctx context.Context, request infrastructureRequest) ([]byte, infrastructureInvocationOutcome) {
	if ctx == nil || inspector.runner == nil {
		return nil, infrastructureInvocationBlocked
	}
	commandContext, cancel := context.WithTimeout(ctx, infrastructureCommandTimeout)
	defer cancel()
	output, err := inspector.runner.run(commandContext, request)
	if commandContext.Err() != nil || len(output) > maxInfrastructureCommandOutput {
		return nil, infrastructureInvocationBlocked
	}
	if errors.Is(err, errInfrastructurePackageAbsent) && request.kind == infrastructureDPKGQuery {
		return nil, infrastructureInvocationPackageAbsent
	}
	if err != nil {
		return nil, infrastructureInvocationBlocked
	}
	return output, infrastructureInvocationPassed
}

func combineInfrastructureStatus(current, next Status) Status {
	if current == StatusFail || next == StatusFail {
		return StatusFail
	}
	if current == StatusBlocked || next == StatusBlocked {
		return StatusBlocked
	}
	return StatusPass
}

func parseDPKGInstalledVersion(output []byte) (version string, installed, parsed bool) {
	if len(output) == 0 || len(output) > maxInfrastructureCommandOutput {
		return "", false, false
	}
	value := strings.TrimSuffix(string(output), "\n")
	if value == "" || strings.ContainsAny(value, "\r\n\x00") {
		return "", false, false
	}
	fields := strings.Split(value, "\t")
	if len(fields) != 2 || fields[0] == "" || fields[1] == "" {
		return "", false, false
	}
	if fields[0] != "installed" {
		return "", false, true
	}
	if !validPackageVersion(fields[1]) {
		return "", false, false
	}
	return fields[1], true, true
}

func validPackageVersion(value string) bool {
	if len(value) == 0 || len(value) > 256 {
		return false
	}
	for _, character := range value {
		if !(character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' || character >= '0' && character <= '9' || strings.ContainsRune(".+:~+-", character)) {
			return false
		}
	}
	return true
}

type aptPolicySource struct {
	key       string
	suite     string
	component string
	arch      string
}

type aptReleaseTuple struct {
	origin    string
	codename  string
	label     string
	arch      string
	component string
}

func parseInstalledAPTSources(output []byte, packageName, installedVersion string) ([]aptPolicySource, bool, bool) {
	if len(output) == 0 || len(output) > maxInfrastructureCommandOutput {
		return nil, false, false
	}
	value := strings.TrimSuffix(string(output), "\n")
	if value == "" || strings.ContainsAny(value, "\r\x00") {
		return nil, false, false
	}
	lines := strings.Split(value, "\n")
	if len(lines) < 3 || lines[0] != packageName+":" {
		return nil, false, false
	}
	inTable := false
	installedHeaderCount := 0
	installedHeaderMatches := false
	currentVersion := ""
	foundInstalled := false
	sources := make([]aptPolicySource, 0, 1)
	seen := make(map[string]bool)
	for _, line := range lines[1:] {
		if line == "  Version table:" {
			if inTable {
				return nil, false, false
			}
			if installedHeaderCount != 1 {
				return nil, false, false
			}
			inTable = true
			continue
		}
		if !inTable {
			if strings.HasPrefix(line, "  Installed: ") {
				installedHeaderCount++
				observedVersion := strings.TrimPrefix(line, "  Installed: ")
				if !validPackageVersion(observedVersion) {
					return nil, false, false
				}
				installedHeaderMatches = observedVersion == installedVersion
			}
			continue
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			return nil, false, false
		}
		fields := strings.Fields(trimmed)
		if len(fields) == 0 {
			return nil, false, false
		}
		if fields[0] == "***" {
			if len(fields) != 3 || !validPackageVersion(fields[1]) || !allASCIIDigits(fields[2]) {
				return nil, false, false
			}
			currentVersion = fields[1]
			if currentVersion == installedVersion {
				foundInstalled = true
			}
			continue
		}
		// A version can be entirely numeric (for example the older Noble
		// ca-certificates release), so recognize the two-field version row
		// before treating a leading integer as a source priority.
		if len(fields) == 2 && validPackageVersion(fields[0]) && allASCIIDigits(fields[1]) {
			currentVersion = fields[0]
			continue
		}
		if allASCIIDigits(fields[0]) {
			if currentVersion == "" || len(fields) < 2 {
				return nil, false, false
			}
			if currentVersion != installedVersion {
				continue
			}
			source, recognized, valid := parseAPTPackageSource(fields[1:])
			if !valid {
				return nil, false, false
			}
			if recognized {
				if seen[source.key] {
					return nil, false, false
				}
				seen[source.key] = true
				sources = append(sources, source)
			}
			continue
		}
		return nil, false, false
	}
	if !inTable || installedHeaderCount != 1 {
		return nil, false, false
	}
	return sources, installedHeaderMatches && foundInstalled && len(sources) > 0, true
}

func parseAPTPackageSource(fields []string) (aptPolicySource, bool, bool) {
	if len(fields) == 1 && fields[0] == "/var/lib/dpkg/status" {
		return aptPolicySource{}, false, true
	}
	if len(fields) != 4 || fields[3] != "Packages" || !validAPTSourceAtom(fields[2]) || fields[0] == "" || len(fields[0]) > 2048 || strings.ContainsAny(fields[0], "\x00\r\n") {
		return aptPolicySource{}, false, false
	}
	suiteComponent := strings.Split(fields[1], "/")
	if len(suiteComponent) != 2 || !validAPTSourceAtom(suiteComponent[0]) || !validAPTSourceAtom(suiteComponent[1]) {
		return aptPolicySource{}, false, false
	}
	return aptPolicySource{key: strings.Join(fields, " "), suite: suiteComponent[0], component: suiteComponent[1], arch: fields[2]}, true, true
}

func validAPTSourceAtom(value string) bool {
	if len(value) == 0 || len(value) > 128 {
		return false
	}
	for _, character := range value {
		if !(character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' || character >= '0' && character <= '9' || strings.ContainsRune("._+-", character)) {
			return false
		}
	}
	return true
}

func parseGlobalAPTPackagePolicy(output []byte) (map[string]aptReleaseTuple, bool) {
	if len(output) == 0 || len(output) > maxInfrastructureCommandOutput {
		return nil, false
	}
	value := strings.TrimSuffix(string(output), "\n")
	if value == "" || strings.ContainsAny(value, "\r\x00") {
		return nil, false
	}
	lines := strings.Split(value, "\n")
	if len(lines) < 2 || lines[0] != "Package files:" {
		return nil, false
	}
	result := make(map[string]aptReleaseTuple)
	var current aptPolicySource
	waitingRelease := false
	for _, line := range lines[1:] {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if trimmed == "Pinned packages:" {
			if waitingRelease {
				return nil, false
			}
			break
		}
		fields := strings.Fields(trimmed)
		if len(fields) >= 2 && allASCIIDigits(fields[0]) {
			if waitingRelease {
				return nil, false
			}
			source, recognized, valid := parseAPTPackageSource(fields[1:])
			if !valid {
				// The status database line is intentionally not a source record.
				if len(fields) == 2 && fields[1] == "/var/lib/dpkg/status" {
					continue
				}
				// Global policy can contain unrelated flat or otherwise
				// nonstandard repositories. Ignore their record here; a required
				// package offered by such a source still fails because its strict
				// package-policy key cannot resolve to a compatible tuple.
				waitingRelease = false
				continue
			}
			if recognized {
				current, waitingRelease = source, true
			}
			continue
		}
		if strings.HasPrefix(trimmed, "release ") {
			if !waitingRelease {
				continue
			}
			tuple, valid := parseAPTReleaseTuple(strings.TrimPrefix(trimmed, "release "))
			if !valid {
				// The same isolation applies to unrelated repositories whose
				// Release metadata is not an Ubuntu-style tuple.
				waitingRelease = false
				continue
			}
			if _, duplicate := result[current.key]; duplicate {
				return nil, false
			}
			result[current.key] = tuple
			waitingRelease = false
			continue
		}
		if waitingRelease {
			return nil, false
		}
	}
	if waitingRelease || len(result) == 0 {
		return nil, false
	}
	return result, true
}

func parseAPTReleaseTuple(value string) (aptReleaseTuple, bool) {
	if len(value) == 0 || len(value) > 4096 {
		return aptReleaseTuple{}, false
	}
	values := make(map[string]string)
	for _, field := range strings.Split(value, ",") {
		key, fieldValue, found := strings.Cut(field, "=")
		if !found || key == "" || fieldValue == "" || len(key) > 32 || len(fieldValue) > 512 || strings.ContainsAny(key, " \t\r\n") || strings.ContainsAny(fieldValue, " \t\r\n") {
			return aptReleaseTuple{}, false
		}
		if _, duplicate := values[key]; duplicate {
			return aptReleaseTuple{}, false
		}
		values[key] = fieldValue
	}
	for _, key := range []string{"o", "n", "l", "c", "b"} {
		if values[key] == "" {
			return aptReleaseTuple{}, false
		}
	}
	return aptReleaseTuple{origin: values["o"], codename: values["n"], label: values["l"], component: values["c"], arch: values["b"]}, true
}

func compatibleUbuntuNobleSource(source aptPolicySource, release aptReleaseTuple, expectedComponent string) bool {
	return validAptSuite(source.suite) && source.component == expectedComponent && source.arch == "amd64" && release.origin == "Ubuntu" && release.codename == "noble" &&
		release.label == "Ubuntu" && release.arch == "amd64" && release.component == expectedComponent
}

func validAptSuite(value string) bool {
	return value == "noble" || value == "noble-updates" || value == "noble-security"
}

func allASCIIDigits(value string) bool {
	if value == "" {
		return false
	}
	for _, character := range value {
		if character < '0' || character > '9' {
			return false
		}
	}
	return true
}

func parsePostgres16MainCluster(output []byte) (matches, parsed bool) {
	if len(output) == 0 || len(output) > maxInfrastructureCommandOutput || output[0] != '[' {
		return false, false
	}
	var records []map[string]json.RawMessage
	if err := json.Unmarshal(output, &records); err != nil {
		return false, false
	}
	matching := make([]map[string]json.RawMessage, 0, 1)
	for _, record := range records {
		version, versionOK := jsonPostgresClusterVersion(record["version"])
		cluster, clusterOK := jsonString(record["cluster"])
		if !versionOK || !clusterOK {
			return false, false
		}
		if version == 16 && cluster == "main" {
			matching = append(matching, record)
		}
	}
	if len(matching) != 1 {
		return false, true
	}
	record := matching[0]
	running, runningOK := jsonInteger(record["running"])
	start, startOK := jsonString(record["start"])
	port, portOK := jsonString(record["port"])
	pgdata, pgdataOK := jsonString(record["pgdata"])
	configdir, configdirOK := jsonString(record["configdir"])
	if !runningOK || !startOK || !portOK || !pgdataOK || !configdirOK || !allASCIIDigits(port) {
		return false, false
	}
	portValue, err := strconv.Atoi(port)
	if err != nil {
		return false, false
	}
	return running == 1 && start == "auto" && portValue > 0 && portValue <= 65535 && pgdata == "/var/lib/postgresql/16/main" && configdir == "/etc/postgresql/16/main", true
}

func jsonInteger(value json.RawMessage) (int, bool) {
	if len(value) == 0 {
		return 0, false
	}
	parsed, err := strconv.Atoi(string(value))
	return parsed, err == nil && string(value) == strconv.Itoa(parsed)
}

func jsonPostgresClusterVersion(value json.RawMessage) (int, bool) {
	if parsed, ok := jsonInteger(value); ok {
		return parsed, true
	}
	if len(value) < 2 || value[0] != '"' || value[len(value)-1] != '"' {
		return 0, false
	}
	canonical := string(value[1 : len(value)-1])
	if !allASCIIDigits(canonical) {
		return 0, false
	}
	parsed, err := strconv.Atoi(canonical)
	return parsed, err == nil && canonical == strconv.Itoa(parsed)
}

func jsonString(value json.RawMessage) (string, bool) {
	if len(value) == 0 {
		return "", false
	}
	var result string
	if err := json.Unmarshal(value, &result); err != nil || result == "" || strings.ContainsAny(result, "\x00\r\n") {
		return "", false
	}
	return result, true
}

type systemctlShow struct {
	loadState     string
	activeState   string
	subState      string
	unitFileState string
	fragmentPath  string
	dropInPaths   string
}

func parseSystemctlShow(output []byte) (systemctlShow, bool) {
	if len(output) == 0 || len(output) > maxInfrastructureCommandOutput {
		return systemctlShow{}, false
	}
	value := strings.TrimSuffix(string(output), "\n")
	if value == "" || strings.ContainsAny(value, "\r\x00") {
		return systemctlShow{}, false
	}
	values := make(map[string]string, 6)
	for _, line := range strings.Split(value, "\n") {
		if len(line) > 512 {
			return systemctlShow{}, false
		}
		key, fieldValue, found := strings.Cut(line, "=")
		if !found || key == "" || len(key) > 64 || len(fieldValue) > 4096 || strings.ContainsAny(key, " \t") || strings.ContainsAny(fieldValue, "\x00\r\n") {
			return systemctlShow{}, false
		}
		switch key {
		case "LoadState", "ActiveState", "SubState", "UnitFileState", "FragmentPath", "DropInPaths":
		default:
			return systemctlShow{}, false
		}
		if fieldValue == "" && key != "DropInPaths" {
			return systemctlShow{}, false
		}
		if _, duplicate := values[key]; duplicate {
			return systemctlShow{}, false
		}
		values[key] = fieldValue
	}
	if len(values) != 6 {
		return systemctlShow{}, false
	}
	return systemctlShow{loadState: values["LoadState"], activeState: values["ActiveState"], subState: values["SubState"], unitFileState: values["UnitFileState"], fragmentPath: values["FragmentPath"], dropInPaths: values["DropInPaths"]}, true
}

func (show systemctlShow) matchesState(clusterUnit bool) bool {
	if show.loadState != "loaded" || show.activeState != "active" || show.subState != "running" {
		return false
	}
	if clusterUnit {
		return show.unitFileState == "enabled" || show.unitFileState == "enabled-runtime"
	}
	return show.unitFileState == "enabled"
}

func (show systemctlShow) matchesInactiveState() bool {
	return show.loadState == "loaded" && show.activeState == "inactive" && show.subState == "dead" && show.unitFileState == "enabled"
}

// matchesCarlinaUnit proves that systemd's effective fragment is exactly the
// root-owned unit already checked against the signed release and that no
// drop-in can override it. It intentionally does not interpret systemd syntax
// or discover files beyond this fixed `systemctl show` observation.
func (show systemctlShow) matchesCarlinaUnit(expectedFragment string) bool {
	return expectedFragment != "" && show.fragmentPath == expectedFragment && show.dropInPaths == ""
}
