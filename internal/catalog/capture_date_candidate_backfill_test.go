package catalog

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestDecodeCandidateBackfillPayloadIsExact(t *testing.T) {
	t.Parallel()
	valid := candidateBackfillPayload{
		RunID:     "00000000-0000-4000-8000-000000000001",
		LibraryID: "00000000-0000-4000-8000-000000000002",
	}
	document, err := json.Marshal(valid)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := decodeCandidateBackfillPayload(document); err != nil || got != valid {
		t.Fatalf("decodeCandidateBackfillPayload() = %+v, %v", got, err)
	}
	for _, value := range []json.RawMessage{
		append(append(json.RawMessage(nil), document...), []byte(" {}")...),
		[]byte(`{"run_id":"00000000-0000-4000-8000-000000000001","library_id":"00000000-0000-4000-8000-000000000002","extra":true}`),
	} {
		if _, err := decodeCandidateBackfillPayload(value); err == nil {
			t.Fatalf("decodeCandidateBackfillPayload(%s) succeeded", value)
		}
	}
}

func TestCandidateBackfillCursorVersionsAndPriority(t *testing.T) {
	t.Parallel()
	if CandidateBackfillJobPriority >= 0 {
		t.Fatalf("CandidateBackfillJobPriority = %d, want deliberately background priority", CandidateBackfillJobPriority)
	}
	if timelineCursorVersion != 13 || folderCursorVersion != 12 {
		t.Fatalf("cursor versions = timeline %d folders %d", timelineCursorVersion, folderCursorVersion)
	}
}

func TestNormalizeCandidateBackfillRejectsWhitespaceAroundIdempotencyKey(t *testing.T) {
	t.Parallel()
	actor := CandidateBackfillActor{
		UserID:    "00000000-0000-4000-8000-000000000001",
		SessionID: "00000000-0000-4000-8000-000000000002",
		CSRFHash:  "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		RequestID: "request-1",
	}
	_, _, err := normalizeCandidateBackfill(actor, "00000000-0000-4000-8000-000000000003", true, CandidateBackfillInput{
		ExpectedGeneration: 0,
		IdempotencyKey:     " key-1234 ",
	})
	if !errors.Is(err, ErrCandidateBackfillInvalidInput) {
		t.Fatalf("normalizeCandidateBackfill() error = %v, want invalid input", err)
	}
}
