package identity

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestNextcloudOriginPinsNeverReachJSON(t *testing.T) {
	value, err := json.Marshal(struct {
		Flow      NextcloudFlow    `json:"flow"`
		Connector ConnectorAccount `json:"connector"`
	}{
		Flow:      NextcloudFlow{ID: "flow", OriginRevisionID: "00000000-0000-4000-8000-000000000001"},
		Connector: ConnectorAccount{ID: "connector", OriginRevisionID: "00000000-0000-4000-8000-000000000002"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(value), "origin_revision") || strings.Contains(string(value), "00000000-0000-4000-8000") {
		t.Fatalf("origin pin leaked to JSON: %s", value)
	}
}
