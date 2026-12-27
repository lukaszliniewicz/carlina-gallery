package catalog

import (
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
)

func TestAlbumItemsProjectionReusesAuthorizedCurrentTimelineContract(t *testing.T) {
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
		if !strings.Contains(albumItemsQuerySQL, fragment) {
			t.Errorf("album item SQL missing %q", fragment)
		}
	}
	if strings.Contains(strings.ToUpper(albumItemsQuerySQL), "\nOFFSET ") {
		t.Fatal("album item SQL must remain keyset/frontier based")
	}
	if !strings.Contains(albumItemsQuerySQL, effectiveCaptureDateSelectorSQL) {
		t.Fatal("album item SQL drifted from the effective capture-date selector")
	}
	if strings.Contains(albumItemsQuerySQL, "object_key") || strings.Contains(albumItemsQuerySQL, "source_filename") == false {
		t.Fatal("album item SQL must expose only the safe filename projection")
	}
}

func TestAlbumItemProjectionKeepsUnresolvedCaptureOutOfUTCFields(t *testing.T) {
	t.Parallel()

	if !strings.Contains(albumItemsQuerySQL, "COALESCE(capture_effective.captured_at, asset.created_at) AS sort_at") {
		t.Fatal("album item projection did not retain import fallback ordering")
	}
	if strings.Contains(albumItemsQuerySQL, "captured_local::timestamptz") {
		t.Fatal("album item projection casts unresolved wall time into UTC")
	}
	if !strings.Contains(albumItemsQuerySQL, "capture_effective.captured_at IS NOT NULL THEN 'capture'") {
		t.Fatal("album item projection date basis is missing")
	}
}
