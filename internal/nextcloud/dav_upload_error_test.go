package nextcloud

import (
	"errors"
	"strings"
	"testing"
)

func TestDAVUploadErrorUsesOnlyClosedStageAndFamily(t *testing.T) {
	for _, test := range []struct {
		stage  DAVUploadStage
		family DAVUploadConflictFamily
		cause  error
	}{
		{DAVUploadStageParentProbe, DAVUploadConflictFamilyConflict, ErrDAVConflict},
		{DAVUploadStageFinalPreflight, DAVUploadConflictFamilyChanged, ErrDAVPrecondition},
		{DAVUploadStageStagingPreflight, "", ErrDAVNotFound},
		{DAVUploadStageStagingPut, DAVUploadConflictFamilyConflict, ErrDAVConflict},
		{DAVUploadStageStagingVerify, DAVUploadConflictFamilyChanged, ErrDAVPrecondition},
		{DAVUploadStagePublishMove, DAVUploadConflictFamilyConflict, ErrDAVConflict},
		{DAVUploadStagePostMoveFinalVerify, DAVUploadConflictFamilyChanged, ErrDAVPrecondition},
		{DAVUploadStagePostMoveStagingVerify, "", ErrDAVUploadPending},
		{DAVUploadStageFinalHashVerify, DAVUploadConflictFamilyChanged, ErrDAVPrecondition},
		{DAVUploadStageTargetedReconcile, DAVUploadConflictFamilyConflict, ErrDAVConflict},
	} {
		err := wrapDAVUploadError(test.stage, test.cause)
		var classified *DAVUploadError
		if !errors.As(err, &classified) {
			t.Fatalf("stage %q did not produce DAVUploadError: %v", test.stage, err)
		}
		if classified.Stage() != test.stage || classified.Family() != test.family {
			t.Fatalf("classified = stage %q family %q, want %q/%q", classified.Stage(), classified.Family(), test.stage, test.family)
		}
		if !errors.Is(err, test.cause) {
			t.Fatalf("classified error %v does not preserve %v", err, test.cause)
		}
		if strings.Contains(err.Error(), string(test.stage)) {
			t.Fatalf("classified error exposes stage detail: %v", err)
		}
	}
}

func TestDAVUploadErrorRejectsUnknownValues(t *testing.T) {
	if err := wrapDAVUploadError("private/path", errors.New("private response body")); err == nil {
		t.Fatal("unknown stage unexpectedly classified")
	}
	if DAVUploadStage("private/path").Valid() || DAVUploadConflictFamily("private family").Valid() {
		t.Fatal("unknown classification value accepted")
	}
	if err := wrapDAVUploadError(DAVUploadStageParentProbe, errors.New("private response body")); strings.Contains(err.Error(), "private response body") {
		t.Fatalf("raw cause leaked through classified error: %v", err)
	}
}
