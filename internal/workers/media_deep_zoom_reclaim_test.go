package workers

import (
	"encoding/json"
	"testing"
)

func TestDecodeDeepZoomReclaimPayloadIsStrict(t *testing.T) {
	t.Parallel()

	payload, err := decodeDeepZoomReclaimPayload(json.RawMessage(`{"eviction_id":"00000000-0000-4000-8000-000000000001"}`))
	if err != nil || payload.EvictionID == "" {
		t.Fatalf("decodeDeepZoomReclaimPayload() = %#v, %v", payload, err)
	}
	for _, document := range []string{
		`{}`,
		`{"eviction_id":"","extra":true}`,
		`{"eviction_id":"x","extra":true}`,
		`{"eviction_id":"x"}{"eviction_id":"y"}`,
		`[]`,
	} {
		if _, err := decodeDeepZoomReclaimPayload(json.RawMessage(document)); err == nil {
			t.Errorf("decodeDeepZoomReclaimPayload(%s) error = nil", document)
		}
	}
}
