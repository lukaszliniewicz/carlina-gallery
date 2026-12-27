//go:build linux

package setupapply

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"io"
	"os"
	"strconv"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

// admitInitialReleasePlatform validates an untrusted local bundle through the
// same no-follow descriptor primitives used by publication. It intentionally
// does not require root ownership: the bundle has not been published yet. A
// successful answer is not a pin for a later mutation; the publisher repeats
// complete verification under its own lock before copying any bytes.
func admitInitialReleasePlatform(
	ctx context.Context,
	plan InitialPlan,
	releaseDirectory string,
	expectedKeyID string,
	trustKeys map[string]ed25519.PublicKey,
) (InitialReleaseAdmissionResult, error) {
	manifest, err := verifyInitialAdmissionEnvelope(ctx, releaseDirectory, expectedKeyID, trustKeys)
	if err != nil {
		return InitialReleaseAdmissionResult{}, err
	}
	if err := ValidateReleaseRuntimePayloadManifest(plan, manifest); err != nil {
		return InitialReleaseAdmissionResult{}, ErrConflict
	}
	return InitialReleaseAdmissionResult{Status: InitialReleaseAdmissionStatusAdmitted}, nil
}

func buildInitialPlanFromAdmittedReleasePlatform(
	ctx context.Context,
	options InitialOptions,
	releaseDirectory string,
	trustKeys map[string]ed25519.PublicKey,
) (InitialPlan, InitialReleaseAdmissionResult, error) {
	manifest, err := verifyInitialAdmissionEnvelope(ctx, releaseDirectory, "", trustKeys)
	if err != nil {
		return InitialPlan{}, InitialReleaseAdmissionResult{}, err
	}
	options.ReleaseTrustKeyID = manifest.KeyID
	plan, err := BuildInitialPlan(options)
	if err != nil {
		return InitialPlan{}, InitialReleaseAdmissionResult{}, ErrInvalidInput
	}
	if err := ValidateInitialReleaseDirectory(plan, releaseDirectory); err != nil {
		return InitialPlan{}, InitialReleaseAdmissionResult{}, err
	}
	if err := ValidateReleaseRuntimePayloadManifest(plan, manifest); err != nil {
		return InitialPlan{}, InitialReleaseAdmissionResult{}, ErrConflict
	}
	return plan, InitialReleaseAdmissionResult{Status: InitialReleaseAdmissionStatusAdmitted}, nil
}

// verifyInitialAdmissionEnvelope authenticates the candidate manifest before
// it can influence plan construction. An empty expectedKeyID means the
// manifest selects itself only after its named key is found in the supplied
// closed map; a nonempty ID is a previously sealed installation pin.
func verifyInitialAdmissionEnvelope(
	ctx context.Context,
	releaseDirectory string,
	expectedKeyID string,
	trustKeys map[string]ed25519.PublicKey,
) (setup.ReleaseManifest, error) {
	source, err := openPublishSourceRoot(releaseDirectory)
	if err != nil {
		return setup.ReleaseManifest{}, ErrUnsafe
	}
	defer unix.Close(source.fd) //nolint:errcheck

	manifestBytes, signature, manifest, err := readPublishEnvelope(ctx, source)
	if err != nil || len(signature) != ed25519.SignatureSize || !validPublishManifestBounds(manifest) {
		return setup.ReleaseManifest{}, ErrConflict
	}
	if expectedKeyID == "" {
		expectedKeyID = manifest.KeyID
	}
	if setup.VerifyReleaseManifest(manifest, signature, expectedKeyID, trustKeys) != nil {
		return setup.ReleaseManifest{}, ErrConflict
	}
	if err := validateInitialAdmissionSchema(manifest); err != nil {
		return setup.ReleaseManifest{}, err
	}
	if err := validateInitialAdmissionTree(ctx, source, manifest, manifestBytes, signature); err != nil {
		return setup.ReleaseManifest{}, err
	}
	return manifest, nil
}

// validateInitialAdmissionSchema proves that the candidate's declared range
// contains the only embedded migration head the generation-zero coordinator
// could initialize. Release package construction makes the same check, but
// admission repeats it so a detached local directory cannot bypass it.
func validateInitialAdmissionSchema(manifest setup.ReleaseManifest) error {
	migrations, err := database.LoadMigrations()
	if err != nil || len(migrations) == 0 {
		return ErrUnavailable
	}
	latest := migrations[len(migrations)-1].Version
	policy := ReleaseDatabaseSchemaPolicy{CandidateMinimum: manifest.SchemaMin, CandidateMaximum: manifest.SchemaMax}
	if !policy.Accepts(latest) {
		return ErrConflict
	}
	return nil
}

// validateInitialAdmissionTree adds content hashing to the publisher's
// descriptor-relative source inventory. The publisher will hash again while
// copying into a root-owned immutable tree; that second check is deliberately
// retained because this read-only admission cannot reserve the source path.
func validateInitialAdmissionTree(
	ctx context.Context,
	source publishSourceRoot,
	manifest setup.ReleaseManifest,
	manifestBytes []byte,
	signature []byte,
) error {
	if err := validatePublishSourceTree(ctx, source, manifest, manifestBytes, signature); err != nil {
		return normalizeInitialAdmissionTreeError(err)
	}
	// Re-read both sidecars after traversal. This catches a same-length sidecar
	// swap that ordinary source inventory metadata alone cannot distinguish.
	currentManifest, currentSignature, _, err := readPublishEnvelope(ctx, source)
	if err != nil || !bytes.Equal(currentManifest, manifestBytes) || !bytes.Equal(currentSignature, signature) {
		return ErrConflict
	}
	for _, entry := range manifest.Files {
		if err := hashInitialAdmissionPayload(ctx, source, entry); err != nil {
			return err
		}
	}
	return nil
}

func normalizeInitialAdmissionTreeError(err error) error {
	if err == ErrUnavailable {
		return ErrUnavailable
	}
	if err == ErrUnsafe {
		return ErrUnsafe
	}
	return ErrConflict
}

func hashInitialAdmissionPayload(ctx context.Context, source publishSourceRoot, entry setup.ReleaseFileEntry) error {
	if ctx == nil || ctx.Err() != nil {
		return ErrUnavailable
	}
	fd, err := openPublishRelative(source.fd, entry.Path)
	if err != nil {
		return ErrUnsafe
	}
	defer unix.Close(fd) //nolint:errcheck
	before, err := publishIdentityForFD(fd)
	if err != nil || before.kind != unix.S_IFREG || before.mountID != source.mountID || before.mode != entry.Mode || before.size != entry.Length {
		return ErrConflict
	}
	readFD, err := unix.Open("/proc/self/fd/"+strconv.Itoa(fd), unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return ErrUnavailable
	}
	reader := os.NewFile(uintptr(readFD), "carlina-release-admission-payload")
	if reader == nil {
		_ = unix.Close(readFD)
		return ErrUnavailable
	}
	defer reader.Close() //nolint:errcheck
	hash := sha256.New()
	if err := copyInitialAdmissionPayload(ctx, hash, reader, entry.Length); err != nil {
		return err
	}
	after, err := publishIdentityForFD(fd)
	if err != nil || !samePublishIdentity(before, after) || !bytes.Equal(hash.Sum(nil), decodePublishDigest(entry.SHA256)) {
		return ErrConflict
	}
	return nil
}

func copyInitialAdmissionPayload(ctx context.Context, digest io.Writer, reader io.Reader, expected int64) error {
	if expected < 0 || expected > maxPublishPayloadBytes() {
		return ErrConflict
	}
	buffer := make([]byte, 32<<10)
	var copied int64
	for copied < expected {
		if ctx == nil || ctx.Err() != nil {
			return ErrUnavailable
		}
		limit := int64(len(buffer))
		if remaining := expected - copied; remaining < limit {
			limit = remaining
		}
		count, readErr := reader.Read(buffer[:int(limit)])
		if count > 0 {
			written, writeErr := digest.Write(buffer[:count])
			if writeErr != nil || written != count {
				return ErrUnavailable
			}
			copied += int64(count)
		}
		if readErr != nil && !(readErr == io.EOF && copied == expected) {
			if readErr == io.EOF {
				return ErrConflict
			}
			return ErrUnavailable
		}
		if count == 0 {
			return ErrConflict
		}
	}
	var extra [1]byte
	if count, readErr := reader.Read(extra[:]); count != 0 || readErr != io.EOF {
		if readErr != nil && readErr != io.EOF {
			return ErrUnavailable
		}
		return ErrConflict
	}
	return nil
}
