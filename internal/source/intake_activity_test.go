package source

import (
	"database/sql"
	"testing"
)

func TestAggregateIntakeActivityPrecedence(t *testing.T) {
	t.Parallel()
	completed := intakeActivityEvidence{
		Visible: true, ScanState: nullable("completed"), PreparationState: nullable("enqueued"), ProjectionState: nullable("clean"),
	}
	cases := []struct {
		name     string
		evidence []intakeActivityEvidence
		want     IntakeActivityState
	}{
		{name: "no sources", want: IntakeActivityNoSource},
		{name: "hidden collaborator source is limited", evidence: []intakeActivityEvidence{{Visible: false}}, want: IntakeActivityLimited},
		{name: "owned DAV renewal wins", evidence: []intakeActivityEvidence{{ReauthorizationNeeded: true}, completed}, want: IntakeActivityReauthorizationRequired},
		{name: "failure wins over active evidence", evidence: []intakeActivityEvidence{{Visible: true, ScanState: nullable("failed")}, {Visible: true, ScanState: nullable("running")}}, want: IntakeActivityFailed},
		{name: "new authority awaiting its first scan is discovery", evidence: []intakeActivityEvidence{{Visible: true}}, want: IntakeActivityDiscovery},
		{name: "discovery precedes preparation", evidence: []intakeActivityEvidence{{Visible: true, ScanState: nullable("running")}, completed}, want: IntakeActivityDiscovery},
		{name: "completed discovery needs preparation", evidence: []intakeActivityEvidence{{Visible: true, ScanState: nullable("completed")}}, want: IntakeActivityDiscoveredNotStarted},
		{name: "cancelled preparation is ready to prepare again", evidence: []intakeActivityEvidence{{Visible: true, ScanState: nullable("completed"), PreparationState: nullable("cancelled"), ProjectionState: nullable("clean")}}, want: IntakeActivityDiscoveredNotStarted},
		{name: "caching", evidence: []intakeActivityEvidence{{Visible: true, ScanState: nullable("completed"), PreparationState: nullable("enqueued"), ProjectionState: nullable("clean"), Cached: 1}}, want: IntakeActivityCaching},
		{name: "inspecting", evidence: []intakeActivityEvidence{{Visible: true, ScanState: nullable("completed"), PreparationState: nullable("enqueued"), ProjectionState: nullable("clean"), Inspecting: 1}}, want: IntakeActivityInspecting},
		{name: "partial ready", evidence: []intakeActivityEvidence{{Visible: true, ScanState: nullable("completed"), PreparationState: nullable("enqueued"), ProjectionState: nullable("clean"), CatalogueReady: 1, Inspecting: 0}, {Visible: true, ScanState: nullable("completed"), PreparationState: nullable("running"), ProjectionState: nullable("refreshing")}}, want: IntakeActivityPartialReady},
		{name: "complete", evidence: []intakeActivityEvidence{completed}, want: IntakeActivityComplete},
		{name: "ready photographs remain cached", evidence: []intakeActivityEvidence{{Visible: true, ScanState: nullable("completed"), PreparationState: nullable("enqueued"), ProjectionState: nullable("clean"), Cached: 138, CatalogueReady: 138}}, want: IntakeActivityComplete},
		{name: "cached photographs under inspection", evidence: []intakeActivityEvidence{{Visible: true, ScanState: nullable("completed"), PreparationState: nullable("enqueued"), ProjectionState: nullable("clean"), Cached: 138, CatalogueReady: 130, Inspecting: 8}}, want: IntakeActivityInspecting},
		{name: "cached evidence still awaiting inspection", evidence: []intakeActivityEvidence{{Visible: true, ScanState: nullable("completed"), PreparationState: nullable("enqueued"), ProjectionState: nullable("clean"), Cached: 138, CatalogueReady: 130, Inspecting: 7}}, want: IntakeActivityCaching},

		{name: "limited stays closed even with visible activity", evidence: []intakeActivityEvidence{{Visible: true, ScanState: nullable("running")}, {Visible: false}}, want: IntakeActivityLimited},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if got := aggregateIntakeActivity(test.evidence); got != test.want {
				t.Fatalf("aggregateIntakeActivity(%+v)=%q want %q", test.evidence, got, test.want)
			}
		})
	}
}

func nullable(value string) sql.NullString { return sql.NullString{String: value, Valid: true} }
