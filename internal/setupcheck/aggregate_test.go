package setupcheck

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

func TestComposeAggregateCompleteOrderedAndSupportedForReadOnlyObservations(t *testing.T) {
	input := AggregateInput{
		Authority:           AuthorityLoadReady,
		Core:                completeCoreReport(),
		Infrastructure:      completeInfrastructureReport(),
		Database:            DatabaseObservation{Topology: StatusPass, Capabilities: StatusPass, Schema: StatusPass},
		CredentialAuthority: StatusPass,
		HTTPReadiness:       StatusPass,
	}
	report := ComposeAggregate(input)
	if report.Version != AggregateReportVersion {
		t.Fatalf("aggregate report version = %d, want %d", report.Version, AggregateReportVersion)
	}
	if !report.Supported {
		t.Fatal("complete read-only aggregate reported unsupported")
	}
	if len(report.Checks) != len(aggregateCheckOrder) {
		t.Fatalf("check count = %d, want %d", len(report.Checks), len(aggregateCheckOrder))
	}
	for index, code := range aggregateCheckOrder {
		if report.Checks[index].Code != code {
			t.Fatalf("check %d = %q, want %q", index, report.Checks[index].Code, code)
		}
	}
	requireAggregateStatus(t, report, AggregateCheckKeyAuthority, StatusPass)
	requireAggregateStatus(t, report, AggregateCheckHTTPReadiness, StatusPass)
	requireAggregateStatus(t, report, AggregateCheckEmbedding, StatusNotApplicable)
	foundSourceLifecycle := false
	for _, check := range report.Checks {
		if check.Code == AggregateCheckSourceWorkerState {
			foundSourceLifecycle = true
			if check.Status != StatusPass || check.Fact != AggregateFactVerified || check.Remediation != RemediationNone {
				t.Fatalf("source lifecycle aggregate check = %#v", check)
			}
			break
		}
	}
	if !foundSourceLifecycle {
		t.Fatal("missing source lifecycle aggregate check")
	}
}

func TestComposeAggregateMapsICCProfileFailureSafely(t *testing.T) {
	infrastructure := completeInfrastructureReport()
	for index := range infrastructure.Checks {
		if infrastructure.Checks[index].Code == InfrastructureCheckICCProfile {
			infrastructure.Checks[index].Status = StatusFail
			infrastructure.Checks[index].Fact = InfrastructureFact("private ICC path /usr/share/color/icc/sRGB.icc")
			break
		}
	}
	report := ComposeAggregate(AggregateInput{
		Authority:      AuthorityLoadReady,
		Core:           completeCoreReport(),
		Infrastructure: infrastructure,
		Database:       DatabaseObservation{Topology: StatusPass, Capabilities: StatusPass, Schema: StatusPass},
	})
	requireAggregateStatus(t, report, AggregateCheckICCProfile, StatusFail)
	requireAggregateRemediation(t, report, AggregateCheckICCProfile, RemediationUseSupportedHost)
	var output bytes.Buffer
	if err := WriteAggregateJSON(&output, report); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output.String(), "private ICC path") || strings.Contains(output.String(), "/usr/share/color/icc/sRGB.icc") {
		t.Fatalf("aggregate JSON leaked ICC observation detail: %s", output.String())
	}
}

func TestComposeAggregateSanitizesCredentialAndReadinessObservations(t *testing.T) {
	for _, test := range []struct {
		name       string
		credential Status
		readiness  Status
		want       Status
	}{
		{name: "credential fail", credential: StatusFail, readiness: StatusPass, want: StatusFail},
		{name: "readiness fail", credential: StatusPass, readiness: StatusFail, want: StatusFail},
		{name: "credential invalid", credential: Status("private key authority"), readiness: StatusPass, want: StatusBlocked},
		{name: "readiness missing", credential: StatusPass, readiness: "", want: StatusBlocked},
	} {
		t.Run(test.name, func(t *testing.T) {
			report := ComposeAggregate(AggregateInput{
				Authority: AuthorityLoadReady, Core: completeCoreReport(), Infrastructure: completeInfrastructureReport(),
				Database:            DatabaseObservation{Topology: StatusPass, Capabilities: StatusPass, Schema: StatusPass},
				CredentialAuthority: test.credential, HTTPReadiness: test.readiness,
			})
			if test.credential != StatusPass {
				requireAggregateStatus(t, report, AggregateCheckKeyAuthority, test.want)
			} else {
				requireAggregateStatus(t, report, AggregateCheckHTTPReadiness, test.want)
			}
			if report.Supported {
				t.Fatal("failed or blocked observation reported supported")
			}
		})
	}
}

func TestAuthorityLoadFactIsClosedAndPreservedByWriter(t *testing.T) {
	report := ComposeAggregate(AggregateInput{Authority: AuthorityLoadReleaseStateAbsent})
	for _, check := range report.Checks {
		if check.Code == AggregateCheckAuthorityLoad {
			if check.Fact != AggregateFactReleaseStateUnavailable {
				t.Fatalf("authority fact = %q", check.Fact)
			}
			break
		}
	}
	var output bytes.Buffer
	if err := WriteAggregateJSON(&output, report); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), `"release_state_unavailable"`) {
		t.Fatalf("authority fact was not preserved: %s", output.String())
	}
}

func TestComposeAggregateSanitizesMissingAndRawComponentFacts(t *testing.T) {
	report := ComposeAggregate(AggregateInput{
		Authority: AuthorityLoadCode("private authority failure /etc/secret"),
		Core: Report{Profile: setup.ProfileUbuntu2404, Checks: []Check{{
			Code: CheckInstallationDocument, Status: StatusPass, Fact: "private https://secret.invalid", Remediation: RemediationNone,
		}}},
		Infrastructure: InfrastructureReport{Version: InfrastructureReportVersion, Checks: []InfrastructureCheck{{
			Code: InfrastructureCheckPackages, Status: StatusFail, Fact: "private package 17.0",
		}}},
		Database:            DatabaseObservation{Topology: Status("private-dsn"), Capabilities: StatusNotApplicable},
		CredentialAuthority: Status("private key authority"),
		HTTPReadiness:       Status("private readiness endpoint"),
	})
	requireAggregateStatus(t, report, AggregateCheckAuthorityLoad, StatusBlocked)
	requireAggregateStatus(t, report, AggregateCheckReleaseState, StatusBlocked)
	requireAggregateStatus(t, report, AggregateCheckPackages, StatusFail)
	requireAggregateStatus(t, report, AggregateCheckDatabaseTopology, StatusBlocked)
	requireAggregateStatus(t, report, AggregateCheckDatabaseCapabilities, StatusBlocked)
	requireAggregateRemediation(t, report, AggregateCheckDatabaseCapabilities, RemediationRetryInspection)

	var output bytes.Buffer
	if err := WriteAggregateJSON(&output, report); err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"secret.invalid", "private package", "private-dsn", "/etc/secret"} {
		if strings.Contains(output.String(), forbidden) {
			t.Fatalf("aggregate JSON leaked %q: %s", forbidden, output.String())
		}
	}
	var decoded AggregateReport
	if err := json.Unmarshal(output.Bytes(), &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Checks) != len(aggregateCheckOrder) {
		t.Fatalf("sanitized JSON has %d checks", len(decoded.Checks))
	}
}

func TestComposeAggregateBlocksDuplicateInfrastructureChecks(t *testing.T) {
	infrastructure := completeInfrastructureReport()
	infrastructure.Checks = append(infrastructure.Checks, InfrastructureCheck{Code: InfrastructureCheckPackages, Status: StatusPass})
	report := ComposeAggregate(AggregateInput{
		Authority:      AuthorityLoadReady,
		Core:           completeCoreReport(),
		Infrastructure: infrastructure,
		Database:       DatabaseObservation{Topology: StatusPass, Capabilities: StatusPass, Schema: StatusPass},
	})
	requireAggregateStatus(t, report, AggregateCheckPackages, StatusBlocked)
}

func TestComposeAggregateMapsEnvironmentContent(t *testing.T) {
	infrastructure := completeInfrastructureReport()
	for index := range infrastructure.Checks {
		if infrastructure.Checks[index].Code == InfrastructureCheckEnvironmentContent {
			infrastructure.Checks[index].Status = StatusFail
			break
		}
	}
	report := ComposeAggregate(AggregateInput{
		Authority:      AuthorityLoadReady,
		Core:           completeCoreReport(),
		Infrastructure: infrastructure,
		Database:       DatabaseObservation{Topology: StatusPass, Capabilities: StatusPass, Schema: StatusPass},
	})
	requireAggregateStatus(t, report, AggregateCheckEnvironmentContent, StatusFail)
	requireAggregateRemediation(t, report, AggregateCheckEnvironmentContent, RemediationReconcileRelease)
}

func TestComposeAggregateRequiresActiveSourceLifecycle(t *testing.T) {
	infrastructure := completeInfrastructureReport()
	for index := range infrastructure.Checks {
		if infrastructure.Checks[index].Code == InfrastructureCheckSourceWorkerState {
			infrastructure.Checks[index].Status = StatusNotApplicable
			break
		}
	}
	report := ComposeAggregate(AggregateInput{
		Authority:      AuthorityLoadReady,
		Core:           completeCoreReport(),
		Infrastructure: infrastructure,
		Database:       DatabaseObservation{Topology: StatusPass, Capabilities: StatusPass, Schema: StatusPass},
	})
	requireAggregateStatus(t, report, AggregateCheckSourceWorkerState, StatusBlocked)
	if report.Supported {
		t.Fatal("not-applicable source lifecycle was accepted")
	}
}

func TestComposeAggregateBlocksDuplicateCoreChecks(t *testing.T) {
	core := completeCoreReport()
	for index := range core.Checks {
		if core.Checks[index].Code == CheckInstallationDocument {
			core.Checks[index].Status = StatusFail
			break
		}
	}
	core.Checks = append(core.Checks, Check{Code: CheckInstallationDocument, Status: StatusPass, Remediation: RemediationNone})
	report := ComposeAggregate(AggregateInput{
		Authority:      AuthorityLoadReady,
		Core:           core,
		Infrastructure: completeInfrastructureReport(),
		Database:       DatabaseObservation{Topology: StatusPass, Capabilities: StatusPass, Schema: StatusPass},
	})
	requireAggregateStatus(t, report, AggregateCheckInstallationDocument, StatusBlocked)
}

func TestComposeAggregateBlocksMismatchedCoreReportVersion(t *testing.T) {
	core := completeCoreReport()
	core.Version = ReportVersion + 1
	report := ComposeAggregate(AggregateInput{
		Authority:      AuthorityLoadReady,
		Core:           core,
		Infrastructure: completeInfrastructureReport(),
		Database:       DatabaseObservation{Topology: StatusPass, Capabilities: StatusPass, Schema: StatusPass},
	})
	requireAggregateStatus(t, report, AggregateCheckInstallationDocument, StatusBlocked)
}

func TestAggregateWritersSanitizeCallerSuppliedFields(t *testing.T) {
	unsafe := AggregateReport{
		Version: AggregateReportVersion, Profile: setup.Profile("private-profile"),
		Checks: []AggregateCheck{{
			Code: AggregateCheckAuthorityLoad, Status: StatusPass, Fact: AggregateFact("private fact"), Remediation: RemediationNone,
		}, {
			Code: AggregateCheckCode("private-code"), Status: StatusPass, Fact: AggregateFact("private-code"), Remediation: RemediationNone,
		}},
	}
	var jsonOutput, humanOutput bytes.Buffer
	if err := WriteAggregateJSON(&jsonOutput, unsafe); err != nil {
		t.Fatal(err)
	}
	if err := WriteAggregateHuman(&humanOutput, unsafe); err != nil {
		t.Fatal(err)
	}
	for _, output := range []string{jsonOutput.String(), humanOutput.String()} {
		if strings.Contains(output, "private") {
			t.Fatalf("writer leaked unsafe input: %s", output)
		}
	}
}

func TestAggregateWriterRejectsVersionOrSupportedMismatch(t *testing.T) {
	unsafe := AggregateReport{Version: AggregateReportVersion + 1, Supported: true, Checks: []AggregateCheck{{
		Code: AggregateCheckAuthorityLoad, Status: StatusPass, Remediation: RemediationNone,
	}}}
	var output bytes.Buffer
	if err := WriteAggregateJSON(&output, unsafe); err != nil {
		t.Fatal(err)
	}
	var report AggregateReport
	if err := json.Unmarshal(output.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	requireAggregateStatus(t, report, AggregateCheckAuthorityLoad, StatusBlocked)
}

func TestAggregateWriterBlocksDuplicateCheckCodesInEitherOrder(t *testing.T) {
	for _, statuses := range [][2]Status{{StatusPass, StatusFail}, {StatusFail, StatusPass}} {
		report := completeAggregateReportForSanitization()
		for index := range report.Checks {
			if report.Checks[index].Code == AggregateCheckAuthorityLoad {
				report.Checks[index].Status = statuses[0]
				break
			}
		}
		report.Checks = append(report.Checks,
			AggregateCheck{Code: AggregateCheckAuthorityLoad, Status: statuses[1], Fact: AggregateFactReady, Remediation: RemediationNone},
		)
		report.Supported = false
		projected := sanitizeAggregateReport(report)
		requireAggregateStatus(t, projected, AggregateCheckAuthorityLoad, StatusBlocked)
		if projected.Supported {
			t.Fatal("duplicate aggregate code report was supported")
		}
		var output bytes.Buffer
		if err := WriteAggregateJSON(&output, report); err != nil {
			t.Fatal(err)
		}
		var written AggregateReport
		if err := json.Unmarshal(output.Bytes(), &written); err != nil {
			t.Fatal(err)
		}
		requireAggregateStatus(t, written, AggregateCheckAuthorityLoad, StatusBlocked)
	}
}

func completeAggregateReportForSanitization() AggregateReport {
	report := newAggregateReport(setup.ProfileUbuntu2404)
	for _, code := range aggregateCheckOrder {
		status := StatusPass
		if code == AggregateCheckEmbedding {
			status = StatusNotApplicable
		}
		report.add(code, status, aggregateFact(status), RemediationNone)
	}
	report.finalize()
	return report
}

func completeCoreReport() Report {
	report := newReport(setup.ProfileUbuntu2404)
	for _, code := range checkOrder {
		report.add(code, StatusPass, "ignored", RemediationNone)
	}
	report.finalize()
	return report
}

func completeInfrastructureReport() InfrastructureReport {
	report := newInfrastructureReport()
	for _, code := range infrastructureCheckOrder {
		status := StatusPass
		if code == InfrastructureCheckOptionalUnits {
			status = StatusNotApplicable
		}
		report.add(code, status, InfrastructureFact("ignored"))
	}
	report.finalize()
	return report
}

func requireAggregateStatus(t *testing.T, report AggregateReport, code AggregateCheckCode, want Status) {
	t.Helper()
	for _, check := range report.Checks {
		if check.Code == code {
			if check.Status != want {
				t.Fatalf("%s status = %s, want %s", code, check.Status, want)
			}
			return
		}
	}
	t.Fatalf("missing aggregate check %s", code)
}

func requireAggregateRemediation(t *testing.T, report AggregateReport, code AggregateCheckCode, want RemediationCode) {
	t.Helper()
	for _, check := range report.Checks {
		if check.Code == code {
			if check.Remediation != want {
				t.Fatalf("%s remediation = %s, want %s", code, check.Remediation, want)
			}
			return
		}
	}
	t.Fatalf("missing aggregate check %s", code)
}
