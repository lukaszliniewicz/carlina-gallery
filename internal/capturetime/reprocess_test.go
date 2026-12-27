package capturetime

import "testing"

func TestResultCountsAdvanceOnlyInsertedBatchResults(t *testing.T) {
	prior := resultCounts{completed: 250, resolved: 248, ambiguous: 1, nonexistent: 1}
	batch := resultCounts{}
	for _, status := range []string{
		string(StatusResolved), string(StatusAmbiguous), string(StatusNonexistent),
	} {
		batch.addStatus(status)
	}

	got := prior.plus(batch)
	want := resultCounts{completed: 253, resolved: 249, ambiguous: 2, nonexistent: 2}
	if !got.equal(want) {
		t.Fatalf("incremental result counts = %+v, want %+v", got, want)
	}

	// A replay that sees only ON CONFLICT rows reports no INSERT RETURNING
	// status, so it must not inflate durable progress before final validation.
	if replay := got.plus(resultCounts{}); !replay.equal(want) {
		t.Fatalf("replayed result counts = %+v, want %+v", replay, want)
	}
}
