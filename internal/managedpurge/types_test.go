package managedpurge

import "testing"

func TestPublicStatusRemainsStorageFree(t *testing.T) {
	status := Status{AssetID: "asset", CurrentRevisionID: "revision", LibraryID: "library", LifecycleGeneration: 2, State: StatePending}
	if status.AssetID == "" || status.State != StatePending || status.FailureCode != FailureNone || status.Replayed {
		t.Fatalf("safe status = %#v", status)
	}
}

func TestFailureClassesRemainDistinct(t *testing.T) {
	for name, err := range map[string]error{"confirmation": ErrConfirmation, "eligible": ErrNotEligible, "unavailable": ErrUnavailable} {
		if err == nil {
			t.Fatalf("%s error is nil", name)
		}
	}
	if ErrConfirmation == ErrNotEligible || ErrNotEligible == ErrUnavailable {
		t.Fatal("purge failure classes collapsed")
	}
}
