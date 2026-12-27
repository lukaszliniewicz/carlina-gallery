package nextcloud

import (
	"errors"
	"fmt"
)

// DAVUploadStage is the closed set of meaningful stages in a Nextcloud
// upload. It is deliberately value-only: it never carries a path, URL,
// filename, provider identity, or response detail.
type DAVUploadStage string

const (
	DAVUploadStageParentProbe           DAVUploadStage = "parent_probe"
	DAVUploadStageFinalPreflight        DAVUploadStage = "final_preflight"
	DAVUploadStageStagingPreflight      DAVUploadStage = "staging_preflight"
	DAVUploadStageStagingPut            DAVUploadStage = "staging_put"
	DAVUploadStageStagingVerify         DAVUploadStage = "staging_verify"
	DAVUploadStagePublishMove           DAVUploadStage = "publish_move"
	DAVUploadStagePostMoveFinalVerify   DAVUploadStage = "post_move_final_verify"
	DAVUploadStagePostMoveStagingVerify DAVUploadStage = "post_move_staging_verify"
	DAVUploadStageFinalHashVerify       DAVUploadStage = "final_hash_verify"
	DAVUploadStageTargetedReconcile     DAVUploadStage = "targeted_reconcile"
)

// Valid reports whether stage is part of the closed upload stage vocabulary.
func (stage DAVUploadStage) Valid() bool {
	switch stage {
	case DAVUploadStageParentProbe, DAVUploadStageFinalPreflight,
		DAVUploadStageStagingPreflight, DAVUploadStageStagingPut,
		DAVUploadStageStagingVerify, DAVUploadStagePublishMove,
		DAVUploadStagePostMoveFinalVerify, DAVUploadStagePostMoveStagingVerify,
		DAVUploadStageFinalHashVerify, DAVUploadStageTargetedReconcile:
		return true
	default:
		return false
	}
}

// DAVUploadConflictFamily distinguishes the safe reason family attached to a
// terminal upload conflict. The values are intentionally generic and closed.
type DAVUploadConflictFamily string

const (
	DAVUploadConflictFamilyConflict  DAVUploadConflictFamily = "conflict"
	DAVUploadConflictFamilyChanged   DAVUploadConflictFamily = "changed"
	DAVUploadConflictFamilyAuthority DAVUploadConflictFamily = "authority"
)

// Valid reports whether family is part of the closed conflict vocabulary.
func (family DAVUploadConflictFamily) Valid() bool {
	switch family {
	case DAVUploadConflictFamilyConflict, DAVUploadConflictFamilyChanged,
		DAVUploadConflictFamilyAuthority:
		return true
	default:
		return false
	}
}

// DAVUploadError carries only a closed stage and, for conflict-like errors, a
// closed family. Its cause is an error of this package, which never repeats an
// answer of the server.
type DAVUploadError struct {
	stage  DAVUploadStage
	family DAVUploadConflictFamily
	cause  error
}

func (err *DAVUploadError) Error() string {
	if err == nil {
		return "nextcloud DAV upload failed"
	}
	return fmt.Sprintf("nextcloud DAV upload failed at %s: %v", err.stage, err.cause)
}

func (err *DAVUploadError) Unwrap() error {
	if err == nil {
		return nil
	}
	return err.cause
}

// Stage returns the closed stage associated with err. A zero value means no
// stage was attached or the error was not a DAVUploadError.
func (err *DAVUploadError) Stage() DAVUploadStage {
	if err == nil {
		return ""
	}
	return err.stage
}

// Family returns the closed conflict family associated with err. Non-conflict
// failures have the empty family.
func (err *DAVUploadError) Family() DAVUploadConflictFamily {
	if err == nil {
		return ""
	}
	return err.family
}

func wrapDAVUploadError(stage DAVUploadStage, cause error) error {
	if cause == nil {
		return nil
	}
	if existing := davUploadErrorIn(cause); existing != nil {
		return cause
	}
	if !stage.Valid() {
		return cause
	}
	return &DAVUploadError{stage: stage, family: davUploadConflictFamily(cause), cause: cause}
}

func davUploadErrorIn(err error) *DAVUploadError {
	var classified *DAVUploadError
	if errors.As(err, &classified) {
		return classified
	}
	return nil
}

func davUploadConflictFamily(err error) DAVUploadConflictFamily {
	switch {
	case errors.Is(err, ErrDAVConflict):
		return DAVUploadConflictFamilyConflict
	case errors.Is(err, ErrDAVPrecondition):
		return DAVUploadConflictFamilyChanged
	default:
		return ""
	}
}
