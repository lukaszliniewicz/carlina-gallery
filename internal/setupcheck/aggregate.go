package setupcheck

import (
	"encoding/json"
	"io"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

// AggregateReportVersion versions the only public setup-check projection.
// Component reports are internal observations and must never be marshalled by
// a command directly.
const AggregateReportVersion = 4

// AggregateCheckCode is a closed check identifier for the composed setup
// report. Core checks retain their established names; setup-specific adapters
// add only fixed names below.
type AggregateCheckCode string

const (
	AggregateCheckAuthorityLoad AggregateCheckCode = "authority_load"

	AggregateCheckInstallationDocument  AggregateCheckCode = "installation_document"
	AggregateCheckReleaseState          AggregateCheckCode = "release_state"
	AggregateCheckLocalRootManifest     AggregateCheckCode = "local_root_manifest"
	AggregateCheckRuntime               AggregateCheckCode = "runtime"
	AggregateCheckOperatingSystem       AggregateCheckCode = "operating_system"
	AggregateCheckPID1                  AggregateCheckCode = "pid1"
	AggregateCheckProfile               AggregateCheckCode = "profile"
	AggregateCheckServiceAccount        AggregateCheckCode = "service_account"
	AggregateCheckReleaseBinding        AggregateCheckCode = "release_binding"
	AggregateCheckCurrentReleaseLink    AggregateCheckCode = "current_release_link"
	AggregateCheckReleaseSignature      AggregateCheckCode = "release_signature"
	AggregateCheckReleaseTree           AggregateCheckCode = "release_tree"
	AggregateCheckReleaseCandidate      AggregateCheckCode = "release_candidate"
	AggregateCheckReleaseRoot           AggregateCheckCode = "release_root"
	AggregateCheckMediaStackRoot        AggregateCheckCode = "media_stack_root"
	AggregateCheckUnitDirectory         AggregateCheckCode = "unit_directory"
	AggregateCheckDataRoot              AggregateCheckCode = "data_root"
	AggregateCheckManagedOriginals      AggregateCheckCode = "managed_originals_root"
	AggregateCheckDerivatives           AggregateCheckCode = "derivatives_root"
	AggregateCheckStaging               AggregateCheckCode = "staging_root"
	AggregateCheckQuarantine            AggregateCheckCode = "quarantine_root"
	AggregateCheckBackupRoot            AggregateCheckCode = "backup_root"
	AggregateCheckRecoveryDirectory     AggregateCheckCode = "recovery_directory"
	AggregateCheckReleaseStateFile      AggregateCheckCode = "release_state_file"
	AggregateCheckLocalRootManifestFile AggregateCheckCode = "local_root_manifest_file"
	AggregateCheckEnvironmentFile       AggregateCheckCode = "environment_file"
	AggregateCheckActiveKeyFile         AggregateCheckCode = "active_key_file"
	AggregateCheckPreviousKeyManifest   AggregateCheckCode = "previous_key_manifest_file"
	AggregateCheckDataFilesystem        AggregateCheckCode = "data_filesystem"
	AggregateCheckDataTopology          AggregateCheckCode = "data_topology"
	AggregateCheckReleaseFilesystem     AggregateCheckCode = "release_media_filesystem"
	AggregateCheckLocalRootBacking      AggregateCheckCode = "local_root_backing_validation"

	AggregateCheckInfrastructureAuthority AggregateCheckCode = "infrastructure_authority"
	AggregateCheckPackages                AggregateCheckCode = "ubuntu_packages"
	AggregateCheckICCProfile              AggregateCheckCode = "srgb_icc_profile"
	AggregateCheckPostgresCluster         AggregateCheckCode = "postgres_cluster_16_main"
	AggregateCheckPostgresUnit            AggregateCheckCode = "postgres_cluster_unit"
	AggregateCheckUnitFiles               AggregateCheckCode = "carlina_unit_files"
	AggregateCheckUnitVerify              AggregateCheckCode = "carlina_unit_verify"
	AggregateCheckUnitState               AggregateCheckCode = "carlina_unit_state"
	AggregateCheckSourceWorkerState       AggregateCheckCode = "carlina_source_worker_lifecycle"
	AggregateCheckMediaWorkerLifecycle    AggregateCheckCode = "media_worker_lifecycle"
	AggregateCheckEnvironmentContent      AggregateCheckCode = "carlina_environment_content_identity"
	AggregateCheckUnitContent             AggregateCheckCode = "carlina_unit_content_identity"
	AggregateCheckOptionalUnits           AggregateCheckCode = "optional_units"

	AggregateCheckDatabaseTopology     AggregateCheckCode = "database_topology"
	AggregateCheckDatabaseCapabilities AggregateCheckCode = "database_capabilities"
	AggregateCheckDatabaseSchema       AggregateCheckCode = "database_schema_current"
	AggregateCheckKeyAuthority         AggregateCheckCode = "credential_key_authority"
	AggregateCheckHTTPReadiness        AggregateCheckCode = "http_readiness"
	AggregateCheckEmbedding            AggregateCheckCode = "embedding_provider"
)

var aggregateCheckOrder = []AggregateCheckCode{
	AggregateCheckAuthorityLoad,
	AggregateCheckInstallationDocument, AggregateCheckReleaseState, AggregateCheckLocalRootManifest,
	AggregateCheckRuntime, AggregateCheckOperatingSystem, AggregateCheckPID1, AggregateCheckProfile,
	AggregateCheckServiceAccount, AggregateCheckReleaseSignature, AggregateCheckReleaseBinding, AggregateCheckCurrentReleaseLink,
	AggregateCheckReleaseCandidate, AggregateCheckReleaseTree, AggregateCheckReleaseRoot, AggregateCheckMediaStackRoot,
	AggregateCheckUnitDirectory, AggregateCheckDataRoot, AggregateCheckManagedOriginals, AggregateCheckDerivatives,
	AggregateCheckStaging, AggregateCheckQuarantine, AggregateCheckBackupRoot, AggregateCheckRecoveryDirectory,
	AggregateCheckReleaseStateFile, AggregateCheckLocalRootManifestFile, AggregateCheckEnvironmentFile,
	AggregateCheckActiveKeyFile, AggregateCheckPreviousKeyManifest, AggregateCheckDataFilesystem, AggregateCheckDataTopology,
	AggregateCheckReleaseFilesystem, AggregateCheckLocalRootBacking,
	AggregateCheckInfrastructureAuthority, AggregateCheckPackages, AggregateCheckICCProfile, AggregateCheckPostgresCluster, AggregateCheckPostgresUnit,
	AggregateCheckUnitFiles, AggregateCheckUnitVerify, AggregateCheckUnitState, AggregateCheckSourceWorkerState, AggregateCheckMediaWorkerLifecycle, AggregateCheckEnvironmentContent, AggregateCheckUnitContent, AggregateCheckOptionalUnits,
	AggregateCheckDatabaseTopology, AggregateCheckDatabaseCapabilities, AggregateCheckDatabaseSchema,
	AggregateCheckKeyAuthority, AggregateCheckHTTPReadiness, AggregateCheckEmbedding,
}

// AuthorityLoadCode is supplied by the command after it loads the fixed
// protected authority. The setupcheck package intentionally does not import
// setupstate, which would create an import cycle.
type AuthorityLoadCode string

const (
	AuthorityLoadReady              AuthorityLoadCode = "ready"
	AuthorityLoadInstallationAbsent AuthorityLoadCode = "installation_unavailable"
	AuthorityLoadReleaseStateAbsent AuthorityLoadCode = "release_state_unavailable"
	AuthorityLoadLocalRootsAbsent   AuthorityLoadCode = "local_roots_unavailable"
	AuthorityLoadEnvelopeAbsent     AuthorityLoadCode = "release_envelope_unavailable"
)

// DatabaseObservation is the strict, redacted result of the fixed peer-auth
// child. It carries status categories only; no database report, query, DSN,
// role, version, or error reaches this composition boundary.
type DatabaseObservation struct {
	Topology     Status
	Capabilities Status
	Schema       Status
}

// AggregateInput contains only component observations. Invalid or incomplete
// values are deliberately converted to blocked checks by ComposeAggregate.
type AggregateInput struct {
	Authority           AuthorityLoadCode
	Core                Report
	Infrastructure      InfrastructureReport
	Database            DatabaseObservation
	CredentialAuthority Status
	HTTPReadiness       Status
}

// AggregateFact is a fixed, display-safe category. It never mirrors a raw
// component fact because component facts are not public presentation input.
type AggregateFact string

const (
	AggregateFactReady                   AggregateFact = "ready"
	AggregateFactUnavailable             AggregateFact = "authority_unavailable"
	AggregateFactInstallationUnavailable AggregateFact = "installation_unavailable"
	AggregateFactReleaseStateUnavailable AggregateFact = "release_state_unavailable"
	AggregateFactLocalRootsUnavailable   AggregateFact = "local_roots_unavailable"
	AggregateFactEnvelopeUnavailable     AggregateFact = "release_envelope_unavailable"
	AggregateFactVerified                AggregateFact = "verified"
	AggregateFactAction                  AggregateFact = "require_operator_action"
	AggregateFactIncomplete              AggregateFact = "observation_incomplete"
	AggregateFactNotConfigured           AggregateFact = "not_configured"
)

// AggregateCheck is the stable, redacted setup-check output record.
type AggregateCheck struct {
	Code        AggregateCheckCode `json:"code"`
	Status      Status             `json:"status"`
	Fact        AggregateFact      `json:"fact"`
	Remediation RemediationCode    `json:"remediation"`
}

// AggregateReport is the complete stable setup-check result for CLI and
// future UI callers. It is supported only when every required check passes
// (or is explicitly not applicable).
type AggregateReport struct {
	Version   int              `json:"version"`
	Profile   setup.Profile    `json:"profile"`
	Supported bool             `json:"supported"`
	Checks    []AggregateCheck `json:"checks"`
}

// ComposeAggregate converts every component into a full, independently
// sanitized report. Missing data never silently disappears or becomes pass.
func ComposeAggregate(input AggregateInput) AggregateReport {
	result := newAggregateReport(input.Core.Profile)
	result.add(AggregateCheckAuthorityLoad, authorityLoadStatus(input.Authority), authorityLoadFact(input.Authority), authorityLoadRemediation(input.Authority))

	core := sanitizeReport(input.Core)
	if input.Core.Version != ReportVersion {
		// A complete set of caller-constructed checks is not a substitute for
		// the inspector's versioned component contract.
		core = sanitizeReport(Report{Profile: input.Core.Profile})
	}
	for _, code := range checkOrder {
		check := coreCheck(core, code)
		result.add(AggregateCheckCode(code), check.Status, aggregateFact(check.Status), check.Remediation)
	}

	for _, code := range infrastructureCheckOrder {
		status := infrastructureStatus(input.Infrastructure, code)
		aggregateCode := AggregateCheckCode(code)
		result.add(aggregateCode, status, safeAggregateFact(aggregateCode, status, ""), infrastructureRemediation(code, status))
	}

	databaseTopology := aggregateObservationStatus(input.Database.Topology)
	databaseCapabilities := aggregateObservationStatus(input.Database.Capabilities)
	databaseSchema := aggregateObservationStatus(input.Database.Schema)
	result.add(AggregateCheckDatabaseTopology, databaseTopology, aggregateFact(databaseTopology), databaseRemediation(databaseTopology))
	result.add(AggregateCheckDatabaseCapabilities, databaseCapabilities, aggregateFact(databaseCapabilities), databaseRemediation(databaseCapabilities))
	result.add(AggregateCheckDatabaseSchema, databaseSchema, aggregateFact(databaseSchema), databaseRemediation(databaseSchema))
	credentialAuthority := aggregateObservationStatus(input.CredentialAuthority)
	httpReadiness := aggregateObservationStatus(input.HTTPReadiness)
	result.add(AggregateCheckKeyAuthority, credentialAuthority, aggregateFact(credentialAuthority), observedReadinessRemediation(credentialAuthority))
	result.add(AggregateCheckHTTPReadiness, httpReadiness, aggregateFact(httpReadiness), observedReadinessRemediation(httpReadiness))
	result.add(AggregateCheckEmbedding, StatusNotApplicable, AggregateFactNotConfigured, RemediationNone)
	result.finalize()
	return result
}

func newAggregateReport(profile setup.Profile) AggregateReport {
	return AggregateReport{Version: AggregateReportVersion, Profile: safeProfile(profile), Checks: make([]AggregateCheck, 0, len(aggregateCheckOrder))}
}

func (report *AggregateReport) add(code AggregateCheckCode, status Status, fact AggregateFact, remediation RemediationCode) {
	report.Checks = append(report.Checks, AggregateCheck{Code: code, Status: status, Fact: fact, Remediation: remediation})
}

func (report *AggregateReport) finalize() {
	report.Supported = true
	for _, check := range report.Checks {
		if check.Status != StatusPass && check.Status != StatusNotApplicable {
			report.Supported = false
			return
		}
	}
}

func authorityLoadStatus(code AuthorityLoadCode) Status {
	if code == AuthorityLoadReady {
		return StatusPass
	}
	if validAuthorityLoadCode(code) {
		return StatusFail
	}
	return StatusBlocked
}

func authorityLoadFact(code AuthorityLoadCode) AggregateFact {
	switch code {
	case AuthorityLoadReady:
		return AggregateFactReady
	case AuthorityLoadInstallationAbsent:
		return AggregateFactInstallationUnavailable
	case AuthorityLoadReleaseStateAbsent:
		return AggregateFactReleaseStateUnavailable
	case AuthorityLoadLocalRootsAbsent:
		return AggregateFactLocalRootsUnavailable
	case AuthorityLoadEnvelopeAbsent:
		return AggregateFactEnvelopeUnavailable
	case "":
		return AggregateFactIncomplete
	default:
		return AggregateFactUnavailable
	}
}

func authorityLoadRemediation(code AuthorityLoadCode) RemediationCode {
	if code == AuthorityLoadReady {
		return RemediationNone
	}
	if validAuthorityLoadCode(code) {
		return RemediationInspectState
	}
	return RemediationRetryInspection
}

func validAuthorityLoadCode(code AuthorityLoadCode) bool {
	switch code {
	case AuthorityLoadReady, AuthorityLoadInstallationAbsent, AuthorityLoadReleaseStateAbsent, AuthorityLoadLocalRootsAbsent, AuthorityLoadEnvelopeAbsent:
		return true
	default:
		return false
	}
}

func coreCheck(report Report, code CheckCode) Check {
	for _, check := range report.Checks {
		if check.Code == code {
			return check
		}
	}
	return Check{Status: StatusBlocked, Remediation: RemediationRetryInspection}
}

func infrastructureStatus(report InfrastructureReport, code InfrastructureCheckCode) Status {
	if report.Version != InfrastructureReportVersion {
		return StatusBlocked
	}
	var result Status
	found := false
	for _, check := range report.Checks {
		if check.Code != code {
			continue
		}
		if found || !validStatus(check.Status) {
			return StatusBlocked
		}
		found = true
		result = check.Status
	}
	if !found {
		return StatusBlocked
	}
	if code == InfrastructureCheckSourceWorkerState && result != StatusPass {
		return StatusBlocked
	}
	return result
}

func aggregateObservationStatus(status Status) Status {
	if status == StatusPass || status == StatusFail || status == StatusBlocked {
		return status
	}
	return StatusBlocked
}

func aggregateFact(status Status) AggregateFact {
	switch status {
	case StatusPass:
		return AggregateFactVerified
	case StatusFail:
		return AggregateFactAction
	case StatusNotApplicable:
		return AggregateFactNotConfigured
	default:
		return AggregateFactIncomplete
	}
}

func infrastructureRemediation(code InfrastructureCheckCode, status Status) RemediationCode {
	if status == StatusPass || status == StatusNotApplicable {
		return RemediationNone
	}
	if status == StatusBlocked {
		return RemediationRetryInspection
	}
	switch code {
	case InfrastructureCheckPackages, InfrastructureCheckICCProfile, InfrastructureCheckPostgresCluster:
		return RemediationUseSupportedHost
	case InfrastructureCheckPostgresUnit, InfrastructureCheckUnitVerify, InfrastructureCheckUnitState, InfrastructureCheckSourceWorkerState, InfrastructureCheckMediaWorkerLifecycle:
		return RemediationConfigureSystemd
	case InfrastructureCheckUnitFiles:
		return RemediationFixPathMetadata
	case InfrastructureCheckEnvironmentContent, InfrastructureCheckUnitContent:
		return RemediationReconcileRelease
	default:
		return RemediationInspectState
	}
}

func databaseRemediation(status Status) RemediationCode {
	return observedReadinessRemediation(status)
}

func observedReadinessRemediation(status Status) RemediationCode {
	if status == StatusPass || status == StatusNotApplicable {
		return RemediationNone
	}
	if status == StatusFail {
		return RemediationInspectState
	}
	return RemediationRetryInspection
}

// WriteAggregateJSON writes exactly the sanitized aggregate contract.
func WriteAggregateJSON(writer io.Writer, report AggregateReport) error {
	return json.NewEncoder(writer).Encode(sanitizeAggregateReport(report))
}

// WriteAggregateHuman writes the same aggregate checks in a compact operator
// format. The writer never uses component messages or host-derived values.
func WriteAggregateHuman(writer io.Writer, report AggregateReport) error {
	report = sanitizeAggregateReport(report)
	state := "not supported"
	if report.Supported {
		state = "supported"
	}
	if _, err := io.WriteString(writer, "Carlina setup check v1: "+state+"\n"); err != nil {
		return err
	}
	for _, check := range report.Checks {
		if _, err := io.WriteString(writer, "["+string(check.Status)+"] "+string(check.Code)+" "+remediationMessage(check.Remediation)+"\n"); err != nil {
			return err
		}
	}
	return nil
}

func sanitizeAggregateReport(report AggregateReport) AggregateReport {
	result := newAggregateReport(report.Profile)
	if report.Version != AggregateReportVersion || report.Supported != aggregateRawSupported(report.Checks) {
		for _, code := range aggregateCheckOrder {
			result.add(code, StatusBlocked, AggregateFactIncomplete, RemediationRetryInspection)
		}
		result.finalize()
		return result
	}
	byCode := make(map[AggregateCheckCode]AggregateCheck, len(report.Checks))
	seen := make(map[AggregateCheckCode]bool, len(report.Checks))
	duplicates := make(map[AggregateCheckCode]bool)
	for _, check := range report.Checks {
		if !validAggregateCode(check.Code) {
			continue
		}
		if seen[check.Code] {
			// Exactly one valid observation is required for every stable code.
			// A duplicate cannot be resolved by choosing a preferred order.
			duplicates[check.Code] = true
			continue
		}
		seen[check.Code] = true
		if !validStatus(check.Status) || !validRemediation(check.Remediation) {
			continue
		}
		byCode[check.Code] = check
	}
	for _, code := range aggregateCheckOrder {
		check, found := byCode[code]
		if !found || duplicates[code] {
			result.add(code, StatusBlocked, AggregateFactIncomplete, RemediationRetryInspection)
			continue
		}
		result.add(code, check.Status, safeAggregateFact(code, check.Status, check.Fact), check.Remediation)
	}
	result.finalize()
	return result
}

func safeAggregateFact(code AggregateCheckCode, status Status, candidate AggregateFact) AggregateFact {
	if code == AggregateCheckAuthorityLoad && status == StatusPass {
		return AggregateFactReady
	}
	if code == AggregateCheckAuthorityLoad && status == StatusFail {
		switch candidate {
		case AggregateFactInstallationUnavailable, AggregateFactReleaseStateUnavailable, AggregateFactLocalRootsUnavailable, AggregateFactEnvelopeUnavailable:
			return candidate
		default:
			return AggregateFactUnavailable
		}
	}
	return aggregateFact(status)
}

func aggregateRawSupported(checks []AggregateCheck) bool {
	if len(checks) == 0 {
		return false
	}
	for _, check := range checks {
		if check.Status != StatusPass && check.Status != StatusNotApplicable {
			return false
		}
	}
	return true
}

func validAggregateCode(code AggregateCheckCode) bool {
	for _, candidate := range aggregateCheckOrder {
		if code == candidate {
			return true
		}
	}
	return false
}
