package capturetime

import "testing"

func TestWithRebuildRequiredFencesInterpretationScopeAndTZData(t *testing.T) {
	t.Parallel()
	resolver := testResolver(t, "UTC")
	zone := "UTC"
	repository := &Repository{resolver: resolver}

	status := repository.withRebuildRequired(Status{
		Active:  &Policy{Timezone: &zone, TZDataVersion: resolver.TZDataVersion(), interpretationScope: InterpretationScopeEXIFOnlyV1},
		Pending: &Policy{Timezone: &zone, TZDataVersion: "test-older", interpretationScope: InterpretationScopeEXIFFilenameV2},
	})
	if !status.Active.RebuildRequired || !status.Pending.RebuildRequired {
		t.Fatalf("rebuild flags = active:%t pending:%t, want both true", status.Active.RebuildRequired, status.Pending.RebuildRequired)
	}

	fresh := repository.withRebuildRequired(Status{
		Active: &Policy{Timezone: &zone, TZDataVersion: resolver.TZDataVersion(), interpretationScope: InterpretationScopeEXIFFilenameV2},
	})
	if fresh.Active.RebuildRequired {
		t.Fatal("current v2 policy unexpectedly requires rebuild")
	}
}
