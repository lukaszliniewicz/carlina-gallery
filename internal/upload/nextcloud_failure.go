package upload

import (
	"errors"

	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

const nextcloudUploadFailureCodePrefix = "nextcloud.upload."

// nextcloudUploadConflictFailureCode returns only a closed, bounded code for
// terminal conflicts. The code is deliberately derived from stage and family
// enums; no provider detail, path, response text, credential, ETag, or hash
// can enter the intent ledger or audit event.
func nextcloudUploadConflictFailureCode(err error) (string, bool) {
	var classified *nextcloud.DAVUploadError
	if errors.As(err, &classified) {
		if code := nextcloudUploadFailureCode(classified.Stage(), classified.Family()); code != "" {
			return code, true
		}
	}

	// The source coordinator deliberately exposes only closed sentinels. When
	// it collapses a failure after DAV publication, retain the known conflict
	// family at the targeted-reconcile stage without guessing a private cause.
	if errors.Is(err, nextcloud.ErrDAVPrecondition) || errors.Is(err, source.ErrChanged) {
		return nextcloudUploadFailureCode(nextcloud.DAVUploadStageTargetedReconcile,
			nextcloud.DAVUploadConflictFamilyChanged), true
	}
	if errors.Is(err, nextcloud.ErrDAVConflict) || errors.Is(err, source.ErrConflict) {
		return nextcloudUploadFailureCode(nextcloud.DAVUploadStageTargetedReconcile,
			nextcloud.DAVUploadConflictFamilyConflict), true
	}
	return "", false
}

func nextcloudUploadFailureCode(stage nextcloud.DAVUploadStage,
	family nextcloud.DAVUploadConflictFamily,
) string {
	if !stage.Valid() || !family.Valid() {
		return ""
	}
	return nextcloudUploadFailureCodePrefix + string(family) + "." + string(stage)
}
