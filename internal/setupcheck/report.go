package setupcheck

import (
	"encoding/json"
	"io"
	"sort"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

// ReportVersion is incremented only for an intentional compatibility change
// to the public, redacted setup-check projection.
const ReportVersion = 2

// Status is a deliberately closed check result.
type Status string

const (
	StatusPass          Status = "pass"
	StatusFail          Status = "fail"
	StatusBlocked       Status = "blocked"
	StatusNotApplicable Status = "not_applicable"
)

// CheckCode identifies one stable setup-check predicate. Values are kept
// deliberately broad: the later package/database/unit inspectors can add
// their own closed checks without making this host core report a command
// runner's diagnostics.
type CheckCode string

const (
	CheckInstallationDocument  CheckCode = "installation_document"
	CheckReleaseState          CheckCode = "release_state"
	CheckLocalRootManifest     CheckCode = "local_root_manifest"
	CheckRuntime               CheckCode = "runtime"
	CheckOperatingSystem       CheckCode = "operating_system"
	CheckPID1                  CheckCode = "pid1"
	CheckProfile               CheckCode = "profile"
	CheckServiceAccount        CheckCode = "service_account"
	CheckReleaseBinding        CheckCode = "release_binding"
	CheckCurrentReleaseLink    CheckCode = "current_release_link"
	CheckReleaseSignature      CheckCode = "release_signature"
	CheckReleaseTree           CheckCode = "release_tree"
	CheckReleaseCandidate      CheckCode = "release_candidate"
	CheckReleaseRoot           CheckCode = "release_root"
	CheckMediaStackRoot        CheckCode = "media_stack_root"
	CheckUnitDirectory         CheckCode = "unit_directory"
	CheckDataRoot              CheckCode = "data_root"
	CheckManagedOriginals      CheckCode = "managed_originals_root"
	CheckDerivatives           CheckCode = "derivatives_root"
	CheckStaging               CheckCode = "staging_root"
	CheckQuarantine            CheckCode = "quarantine_root"
	CheckBackupRoot            CheckCode = "backup_root"
	CheckRecoveryDirectory     CheckCode = "recovery_directory"
	CheckReleaseStateFile      CheckCode = "release_state_file"
	CheckLocalRootManifestFile CheckCode = "local_root_manifest_file"
	CheckEnvironmentFile       CheckCode = "environment_file"
	CheckActiveKeyFile         CheckCode = "active_key_file"
	CheckPreviousKeyManifest   CheckCode = "previous_key_manifest_file"
	CheckDataFilesystem        CheckCode = "data_filesystem"
	CheckDataTopology          CheckCode = "data_topology"
	CheckReleaseFilesystem     CheckCode = "release_media_filesystem"
	CheckLocalRootBacking      CheckCode = "local_root_backing_validation"
)

var checkOrder = []CheckCode{
	CheckInstallationDocument, CheckReleaseState, CheckLocalRootManifest,
	CheckRuntime, CheckOperatingSystem, CheckPID1, CheckProfile,
	CheckServiceAccount, CheckReleaseSignature, CheckReleaseBinding, CheckCurrentReleaseLink,
	CheckReleaseCandidate, CheckReleaseTree,
	CheckReleaseRoot, CheckMediaStackRoot, CheckUnitDirectory,
	CheckDataRoot, CheckManagedOriginals, CheckDerivatives, CheckStaging,
	CheckQuarantine, CheckBackupRoot, CheckRecoveryDirectory,
	CheckReleaseStateFile, CheckLocalRootManifestFile, CheckEnvironmentFile,
	CheckActiveKeyFile, CheckPreviousKeyManifest, CheckDataFilesystem, CheckDataTopology,
	CheckReleaseFilesystem,
	CheckLocalRootBacking,
}

// RemediationCode is a fixed, actionable category. It intentionally carries
// no host-derived details; operators use the protected local state with a
// root shell when a category needs investigation.
type RemediationCode string

const (
	RemediationNone                 RemediationCode = "none"
	RemediationInspectState         RemediationCode = "inspect_state"
	RemediationUseSupportedHost     RemediationCode = "use_supported_host"
	RemediationConfigureSystemd     RemediationCode = "configure_systemd"
	RemediationFixServiceAccount    RemediationCode = "fix_service_account"
	RemediationFixPathMetadata      RemediationCode = "fix_path_metadata"
	RemediationUseSupportedStorage  RemediationCode = "use_supported_storage"
	RemediationVerifyRelease        RemediationCode = "verify_release"
	RemediationReconcileRelease     RemediationCode = "reconcile_release"
	RemediationValidateLocalBacking RemediationCode = "validate_local_backing"
	RemediationRetryInspection      RemediationCode = "retry_inspection"
)

// Check is one redacted result. Fact is selected from a closed vocabulary by
// the inspector and writers sanitize it again before projection.
type Check struct {
	Code        CheckCode       `json:"code"`
	Status      Status          `json:"status"`
	Fact        string          `json:"fact"`
	Remediation RemediationCode `json:"remediation"`
	Message     string          `json:"message"`
}

// Report is a deterministic, safe-to-display setup-check result. It contains
// no error values, paths, hosts, IDs, environment values, or command output.
type Report struct {
	Version   int           `json:"version"`
	Profile   setup.Profile `json:"profile"`
	Supported bool          `json:"supported"`
	Checks    []Check       `json:"checks"`
}

func newReport(profile setup.Profile) Report {
	return Report{Version: ReportVersion, Profile: safeProfile(profile)}
}

func (report *Report) add(code CheckCode, status Status, fact string, remediation RemediationCode) {
	if report == nil {
		return
	}
	report.Checks = append(report.Checks, Check{
		Code: code, Status: status, Fact: fact, Remediation: remediation,
		Message: remediationMessage(remediation),
	})
}

func (report *Report) finalize() {
	if report == nil {
		return
	}
	sort.SliceStable(report.Checks, func(first, second int) bool {
		return checkIndex(report.Checks[first].Code) < checkIndex(report.Checks[second].Code)
	})
	report.Supported = true
	for _, check := range report.Checks {
		if check.Status != StatusPass && check.Status != StatusNotApplicable {
			report.Supported = false
			break
		}
	}
}

// WriteJSON writes the versioned report in its stable redacted JSON form.
// A caller-provided Report is sanitized rather than trusted as presentation
// authority, so accidental errors or host values cannot be projected.
func WriteJSON(writer io.Writer, report Report) error {
	return json.NewEncoder(writer).Encode(sanitizeReport(report))
}

// WriteHuman writes the same redacted contract in a compact stable form.
func WriteHuman(writer io.Writer, report Report) error {
	report = sanitizeReport(report)
	if _, err := io.WriteString(writer, "Carlina setup check v2: "); err != nil {
		return err
	}
	if report.Supported {
		if _, err := io.WriteString(writer, "supported\n"); err != nil {
			return err
		}
	} else if _, err := io.WriteString(writer, "not supported\n"); err != nil {
		return err
	}
	for _, check := range report.Checks {
		line := "[" + string(check.Status) + "] " + string(check.Code) + " " + check.RemediationMessage() + "\n"
		if _, err := io.WriteString(writer, line); err != nil {
			return err
		}
	}
	return nil
}

func (check Check) RemediationMessage() string { return remediationMessage(check.Remediation) }

func sanitizeReport(report Report) Report {
	result := newReport(report.Profile)
	if report.Version != ReportVersion {
		for _, code := range checkOrder {
			result.add(code, StatusBlocked, "", RemediationRetryInspection)
		}
		result.finalize()
		return result
	}
	byCode := make(map[CheckCode]Check, len(report.Checks))
	seen := make(map[CheckCode]bool, len(report.Checks))
	duplicates := make(map[CheckCode]bool)
	for _, check := range report.Checks {
		if checkIndex(check.Code) >= len(checkOrder) {
			continue
		}
		if seen[check.Code] {
			// A duplicate valid code is ambiguous regardless of its order or
			// status. Never preserve a caller-chosen occurrence.
			duplicates[check.Code] = true
			continue
		}
		seen[check.Code] = true
		if !validStatus(check.Status) || !validRemediation(check.Remediation) {
			continue
		}
		byCode[check.Code] = check
	}
	for _, code := range checkOrder {
		check, found := byCode[code]
		if !found || duplicates[code] {
			result.add(code, StatusBlocked, "", RemediationRetryInspection)
			continue
		}
		result.add(code, check.Status, safeFact(code, check.Status), check.Remediation)
	}
	result.finalize()
	return result
}

func safeProfile(profile setup.Profile) setup.Profile {
	if profile == setup.ProfileUbuntu2404 || profile == setup.ProfileWSL2 {
		return profile
	}
	return "unknown"
}

func checkIndex(code CheckCode) int {
	for index, candidate := range checkOrder {
		if candidate == code {
			return index
		}
	}
	return len(checkOrder)
}

func validStatus(status Status) bool {
	return status == StatusPass || status == StatusFail || status == StatusBlocked || status == StatusNotApplicable
}

func validRemediation(code RemediationCode) bool {
	switch code {
	case RemediationNone, RemediationInspectState, RemediationUseSupportedHost,
		RemediationConfigureSystemd, RemediationFixServiceAccount,
		RemediationFixPathMetadata, RemediationUseSupportedStorage,
		RemediationVerifyRelease, RemediationReconcileRelease,
		RemediationValidateLocalBacking, RemediationRetryInspection:
		return true
	default:
		return false
	}
}

func safeFact(code CheckCode, status Status) string {
	if status == StatusNotApplicable {
		return "not_configured"
	}
	if status == StatusBlocked {
		switch code {
		case CheckLocalRootBacking:
			return "integration_deferred"
		case CheckCurrentReleaseLink:
			return "activation_link_unavailable"
		default:
			return "observation_incomplete"
		}
	}
	if status == StatusPass {
		switch code {
		case CheckRuntime:
			return "linux_amd64"
		case CheckOperatingSystem:
			return "ubuntu_24_04"
		case CheckPID1:
			return "systemd_pid1"
		case CheckProfile:
			return "profile_match"
		case CheckServiceAccount:
			return "service_identity_match"
		case CheckReleaseSignature:
			return "signature_verified"
		case CheckReleaseBinding:
			return "release_bound"
		case CheckReleaseTree:
			return "payload_tree_verified"
		case CheckDataFilesystem:
			return "filesystem_supported"
		default:
			return "observed_match"
		}
	}
	return "require_operator_action"
}

func remediationMessage(code RemediationCode) string {
	switch code {
	case RemediationNone:
		return "No action required."
	case RemediationInspectState:
		return "Inspect immutable setup authority."
	case RemediationUseSupportedHost:
		return "Use the supported host profile."
	case RemediationConfigureSystemd:
		return "Configure systemd before retrying."
	case RemediationFixServiceAccount:
		return "Repair the fixed service account."
	case RemediationFixPathMetadata:
		return "Repair declared path metadata."
	case RemediationUseSupportedStorage:
		return "Move declared data to supported storage."
	case RemediationVerifyRelease:
		return "Use a verified supported release."
	case RemediationReconcileRelease:
		return "Reconcile the recorded release operation."
	case RemediationValidateLocalBacking:
		return "Validate local-source backing before enabling it."
	case RemediationRetryInspection:
		return "Retry the read-only inspection."
	default:
		return "Inspect immutable setup authority."
	}
}
