package setupcheck

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimecontract"
)

func TestInfrastructureMediaWorkerLifecycleClosedStateMatrix(t *testing.T) {
	input := infrastructureInput(t)
	mediaUnit := runtimecontract.MediaWorkerUnitName
	for _, test := range []struct {
		name      string
		authority MediaRuntimeAuthorityState
		unit      string
		unitState Status
		lifecycle Status
		wantSafe  bool
	}{
		{name: "active running", authority: MediaRuntimeAuthorityActive, unit: capturedNobleAppShowAt(input.Installation.UnitDirectory + "/" + mediaUnit), unitState: StatusPass, lifecycle: StatusPass, wantSafe: true},
		{name: "active stopped", authority: MediaRuntimeAuthorityActive, unit: enabledInactiveAppShowAt(input.Installation.UnitDirectory + "/" + mediaUnit), unitState: StatusFail, lifecycle: StatusFail},
		{name: "inactive enabled dead", authority: MediaRuntimeAuthorityInactive, unit: enabledInactiveAppShowAt(input.Installation.UnitDirectory + "/" + mediaUnit), unitState: StatusPass, lifecycle: StatusNotApplicable, wantSafe: true},
		{name: "inactive disabled", authority: MediaRuntimeAuthorityInactive, unit: capturedNobleInactiveAppShowAt(input.Installation.UnitDirectory + "/" + mediaUnit), unitState: StatusFail, lifecycle: StatusNotApplicable},
		{name: "blocked authority", authority: MediaRuntimeAuthorityBlocked, unit: capturedNobleAppShowAt(input.Installation.UnitDirectory + "/" + mediaUnit), unitState: StatusBlocked, lifecycle: StatusBlocked},
		{name: "unknown authority", authority: MediaRuntimeAuthorityState("private"), unit: capturedNobleAppShowAt(input.Installation.UnitDirectory + "/" + mediaUnit), unitState: StatusBlocked, lifecycle: StatusBlocked},
	} {
		t.Run(test.name, func(t *testing.T) {
			runner, files := happyInfrastructureFakes(input.Installation)
			runner.set(infrastructureRequest{kind: infrastructureSystemctlShow, unit: mediaUnit}, []byte(test.unit), nil)
			authority := MediaRuntimeAuthorityObserverFunc(func(context.Context) MediaRuntimeAuthorityState { return test.authority })
			report := newInfrastructureInspectorForTestWithMediaRuntimeAuthority(runner, files, authority).InspectInfrastructure(context.Background(), input)
			requireInfrastructureStatus(t, report, InfrastructureCheckUnitState, test.unitState)
			requireInfrastructureStatus(t, report, InfrastructureCheckMediaWorkerLifecycle, test.lifecycle)
			if report.Supported != test.wantSafe {
				t.Fatalf("supported = %v, want %v", report.Supported, test.wantSafe)
			}
		})
	}
}

func TestComposeAggregateMediaWorkerLifecycleIsOrderedAndClosed(t *testing.T) {
	input := AggregateInput{
		Authority:           AuthorityLoadReady,
		Core:                completeCoreReport(),
		Infrastructure:      completeInfrastructureReport(),
		Database:            DatabaseObservation{Topology: StatusPass, Capabilities: StatusPass, Schema: StatusPass},
		CredentialAuthority: StatusPass,
		HTTPReadiness:       StatusPass,
	}
	for _, test := range []struct {
		name      string
		status    Status
		want      Status
		wantFact  AggregateFact
		wantRemed RemediationCode
	}{
		{name: "active", status: StatusPass, want: StatusPass, wantFact: AggregateFactVerified, wantRemed: RemediationNone},
		{name: "inactive", status: StatusNotApplicable, want: StatusNotApplicable, wantFact: AggregateFactNotConfigured, wantRemed: RemediationNone},
		{name: "failed", status: StatusFail, want: StatusFail, wantFact: AggregateFactAction, wantRemed: RemediationConfigureSystemd},
		{name: "blocked", status: StatusBlocked, want: StatusBlocked, wantFact: AggregateFactIncomplete, wantRemed: RemediationRetryInspection},
	} {
		t.Run(test.name, func(t *testing.T) {
			component := input.Infrastructure
			for index := range component.Checks {
				if component.Checks[index].Code == InfrastructureCheckMediaWorkerLifecycle {
					component.Checks[index].Status = test.status
					break
				}
			}
			input.Infrastructure = component
			report := ComposeAggregate(input)
			if len(report.Checks) != len(aggregateCheckOrder) {
				t.Fatalf("aggregate check count = %d, want %d", len(report.Checks), len(aggregateCheckOrder))
			}
			for index, code := range aggregateCheckOrder {
				if report.Checks[index].Code != code {
					t.Fatalf("aggregate check %d = %q, want %q", index, report.Checks[index].Code, code)
				}
			}
			for _, check := range report.Checks {
				if check.Code != AggregateCheckMediaWorkerLifecycle {
					continue
				}
				if check.Status != test.want || check.Fact != test.wantFact || check.Remediation != test.wantRemed {
					t.Fatalf("media lifecycle aggregate = %#v", check)
				}
				return
			}
			t.Fatal("missing media lifecycle aggregate")
		})
	}
	unsafe := input
	unsafe.Infrastructure.Checks = append(unsafe.Infrastructure.Checks, InfrastructureCheck{Code: InfrastructureCheckMediaWorkerLifecycle, Status: StatusPass})
	report := ComposeAggregate(unsafe)
	for _, check := range report.Checks {
		if check.Code == AggregateCheckMediaWorkerLifecycle && check.Status != StatusBlocked {
			t.Fatalf("duplicate media lifecycle was not blocked: %#v", check)
		}
	}
	encodedBytes, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	encoded := string(encodedBytes)
	if strings.Contains(encoded, "private") {
		t.Fatalf("aggregate media lifecycle leaked private data: %s", encoded)
	}
}

func enabledInactiveAppShowAt(fragment string) string {
	return "LoadState=loaded\nActiveState=inactive\nSubState=dead\nUnitFileState=enabled\nFragmentPath=" + fragment + "\nDropInPaths=\n"
}
