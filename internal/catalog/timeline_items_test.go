package catalog

import (
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
)

func TestTimelineItemsProjectionReusesAuthorizedCurrentTimelineContract(t *testing.T) {
	t.Parallel()

	for _, fragment := range []string{
		"FROM unnest($2::text[], $3::text[], $4::text[]) WITH ORDINALITY",
		"asset.current_revision_id = requested.revision_id::uuid",
		"membership.user_id = $1::uuid",
		"membership.state = 'active'",
		"gallery_user.state = 'active'",
		"asset.state = 'active'",
		"revision.state = 'ready'",
		"current_revision_blob.state = 'available'",
		"current_revision_blob.purpose IN ('original', 'cache', 'source')",
		"ORDER BY input_ordinal ASC",
		access.CurrentAssetSourceVisibilitySQL,
	} {
		if !strings.Contains(timelineItemsQuerySQL, fragment) {
			t.Errorf("item SQL missing %q", fragment)
		}
	}
	if strings.Contains(strings.ToUpper(timelineItemsQuerySQL), "\nOFFSET ") {
		t.Fatal("item SQL must remain keyset/frontier based")
	}
	if !strings.Contains(timelineItemsQuerySQL, effectiveCaptureDateSelectorSQL) {
		t.Fatal("item SQL drifted from the effective capture-date selector")
	}
	if strings.Contains(timelineItemsQuerySQL, "object_key") || strings.Contains(timelineItemsQuerySQL, "source_filename") == false {
		t.Fatal("item SQL must expose only the safe filename projection")
	}
}

func TestTimelineItemProjectionKeepsUnresolvedCaptureOutOfUTCFields(t *testing.T) {
	t.Parallel()

	if !strings.Contains(timelineItemsQuerySQL, "COALESCE(capture_effective.captured_at, asset.created_at) AS sort_at") {
		t.Fatal("item projection did not retain import fallback ordering")
	}
	if strings.Contains(timelineItemsQuerySQL, "captured_local::timestamptz") {
		t.Fatal("item projection casts unresolved wall time into UTC")
	}
	if !strings.Contains(timelineItemsQuerySQL, "capture_effective.captured_at IS NOT NULL THEN 'capture'") {
		t.Fatal("item projection date basis is missing")
	}
}
