package setupapply

import "context"

// ReleasePublishStatus is the closed outcome of the two durable publisher
// boundaries. It never carries an artifact path, release identity, digest, or
// operating-system diagnostic.
type ReleasePublishStatus string

const (
	ReleasePublishStatusCreated   ReleasePublishStatus = "created"
	ReleasePublishStatusUnchanged ReleasePublishStatus = "unchanged"
)

// ReleasePublishResult reports the separately durable state reservation and
// immutable tree publication outcomes. It does not mean the release is
// activated: this primitive never changes CurrentReleaseLink, systemd, the
// database, or a running service.
type ReleasePublishResult struct {
	State ReleasePublishStatus
	Tree  ReleasePublishStatus
}

// PublishSignedRelease validates one local unpacked signed bundle and publishes
// its immutable tree under the sealed release root. It is a Linux/WSL-only,
// root-held setup primitive. Composition must run read-only setup qualification
// before and after it, and activation/recovery remain separate operations.
func PublishSignedRelease(ctx context.Context, plan InitialPlan, bundleRoot string, operationID string) (ReleasePublishResult, error) {
	return publishSignedRelease(ctx, plan, bundleRoot, operationID)
}
