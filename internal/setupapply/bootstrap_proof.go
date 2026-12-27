package setupapply

import (
	"context"
	"errors"
	"os"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

// BootstrapProofStatus is the closed, non-sensitive outcome of the protected
// bootstrap-proof publication boundary.
type BootstrapProofStatus string

const (
	BootstrapProofStatusCreated         BootstrapProofStatus = "created"
	BootstrapProofStatusUnchanged       BootstrapProofStatus = "unchanged"
	BootstrapProofStatusClosed          BootstrapProofStatus = "closed"
	BootstrapProofStatusPendingRecovery BootstrapProofStatus = "pending_recovery"
)

// BootstrapProofResult deliberately exposes neither the proof nor a path,
// request identifier, database state, or child-process diagnostics.
type BootstrapProofResult struct {
	Status BootstrapProofStatus
}

// BootstrapProofIssueStatus is the closed child-side outcome after it has
// reached the identity repository. Issued is the only status that permits the
// root process to publish the supplied proof sink.
type BootstrapProofIssueStatus string

const (
	BootstrapProofIssueStatusIssued  BootstrapProofIssueStatus = "issued"
	BootstrapProofIssueStatusClosed  BootstrapProofIssueStatus = "closed"
	BootstrapProofIssueStatusPending BootstrapProofIssueStatus = "pending"
)

// BootstrapProofIssueResult contains only a closed status. The one-time proof
// remains exclusively in proofSink and never crosses this interface in memory
// as a returned value.
type BootstrapProofIssueResult struct {
	Status BootstrapProofIssueStatus
}

// BootstrapProofVerificationStatus is the closed child-side result of a
// read-only bootstrap-ledger check for an already-written proof sink.
type BootstrapProofVerificationStatus string

const (
	BootstrapProofVerificationStatusUsable  BootstrapProofVerificationStatus = "usable"
	BootstrapProofVerificationStatusPending BootstrapProofVerificationStatus = "pending"
	BootstrapProofVerificationStatusClosed  BootstrapProofVerificationStatus = "closed"
)

// BootstrapProofVerificationResult contains no proof, token hash, database
// identifier, path, or diagnostic. Pending intentionally covers stale,
// claimed, rotated, expired, mismatched, and otherwise ambiguous evidence.
type BootstrapProofVerificationResult struct {
	Status BootstrapProofVerificationStatus
}

// BootstrapProofIssuer is the narrow bridge from root-held authority and the
// verified accepted galleryd descriptor to a service-identity repository call.
// The root bridge owns both descriptors and closes them after this method
// returns. Implementations must neither close them nor reopen a release path.
type BootstrapProofIssuer interface {
	IssueBootstrapProof(context.Context, setup.InstallationDocument, *os.File, *os.File) (BootstrapProofIssueResult, error)
	VerifyBootstrapProof(context.Context, setup.InstallationDocument, *os.File, *os.File) (BootstrapProofVerificationResult, error)
}

// BootstrapProofRotator is the narrow installed-host recovery bridge. Rotation
// invalidates every outstanding bootstrap proof and claimed browser session
// before writing a replacement into the protected sink. Implementations must
// retain the same descriptor-only boundary as BootstrapProofIssuer.
type BootstrapProofRotator interface {
	RotateBootstrapProof(context.Context, setup.InstallationDocument, *os.File, *os.File) (BootstrapProofIssueResult, error)
	VerifyBootstrapProof(context.Context, setup.InstallationDocument, *os.File, *os.File) (BootstrapProofVerificationResult, error)
}

type bootstrapProofVerifier interface {
	VerifyBootstrapProof(context.Context, setup.InstallationDocument, *os.File, *os.File) (BootstrapProofVerificationResult, error)
}

var (
	// ErrBootstrapPending means a proof issue may already have committed but a
	// matching protected artifact cannot yet be safely published. It exposes no
	// proof, request, durable identifier, filesystem path, or database detail;
	// recovery is deliberately explicit rather than silently issuing again.
	ErrBootstrapPending = errors.New("bootstrap proof publication requires recovery")
)

// ProvisionBootstrapProof issues and publishes the initial operator proof for
// exactly one accepted release operation. It is intentionally not a public CLI
// action and accepts no caller-selected path, command, or request identifier.
func ProvisionBootstrapProof(ctx context.Context, plan InitialPlan, operationID string, issuer BootstrapProofIssuer) (BootstrapProofResult, error) {
	return provisionBootstrapProof(ctx, plan, operationID, issuer)
}

// RotateInstalledBootstrapProof explicitly replaces the protected first-admin
// proof for the exact accepted installed release. It accepts no path, proof,
// release identifier, or request identifier and never returns secret material.
func RotateInstalledBootstrapProof(ctx context.Context, rotator BootstrapProofRotator) (BootstrapProofResult, error) {
	return rotateInstalledBootstrapProof(ctx, rotator)
}
