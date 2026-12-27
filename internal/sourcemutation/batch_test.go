package sourcemutation

import (
	"encoding/json"
	"testing"
)

func TestBatchInputValidationAndDigestPreserveSelectionOrder(t *testing.T) {
	first := "00000000-0000-4000-8000-000000000001"
	second := "00000000-0000-4000-8000-000000000002"
	revision := "00000000-0000-4000-8000-000000000003"
	if !validBatchInput(BatchInput{IdempotencyKey: "bulk-trash-1", Items: []BatchItemInput{{AssetID: first, ExpectedRevisionID: revision}, {AssetID: second, ExpectedRevisionID: revision}}}) {
		t.Fatal("valid bounded ordered batch rejected")
	}
	if validBatchInput(BatchInput{IdempotencyKey: "bulk-trash-1", Items: []BatchItemInput{{AssetID: first, ExpectedRevisionID: revision}, {AssetID: first, ExpectedRevisionID: revision}}}) {
		t.Fatal("duplicate asset accepted")
	}
	left := []BatchItemInput{{AssetID: first, ExpectedRevisionID: revision}, {AssetID: second, ExpectedRevisionID: revision}}
	right := []BatchItemInput{{AssetID: second, ExpectedRevisionID: revision}, {AssetID: first, ExpectedRevisionID: revision}}
	if batchDigest("start", 1, left) == batchDigest("start", 1, right) {
		t.Fatal("selection-order digest collision")
	}
}

func TestBatchPayloadIsClosedAndSequenceBounded(t *testing.T) {
	valid, _ := json.Marshal(batchPayload{BatchID: "00000000-0000-4000-8000-000000000001", Generation: 1, Sequence: 4})
	if got, err := decodeBatchPayload(valid); err != nil || got.Sequence != 4 {
		t.Fatalf("decodeBatchPayload() = %+v, %v", got, err)
	}
	if _, err := decodeBatchPayload(json.RawMessage(`{"batch_id":"00000000-0000-4000-8000-000000000001","generation":1,"sequence":0,"path":"private"}`)); err == nil {
		t.Fatal("payload with private extra field accepted")
	}
}
