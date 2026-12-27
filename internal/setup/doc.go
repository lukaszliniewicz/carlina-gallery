// Package setup defines the pure, versioned authority documents used by the
// supported host setup workflow. It deliberately performs no filesystem,
// process, network, or database work. Privileged adapters and runtime wiring
// must consume these validated values rather than reimplementing their rules.
package setup

import "errors"

var (
	// ErrInvalidInstallationDocument is returned for malformed, unsupported,
	// non-canonical, or unsafe installation authority. It never includes a
	// caller supplied path, origin, identifier, or secret-bearing value.
	ErrInvalidInstallationDocument = errors.New("invalid installation document")

	// ErrInvalidReleaseState is returned for malformed, non-canonical, or
	// generation-incompatible mutable release authority.
	ErrInvalidReleaseState = errors.New("invalid release state")

	// ErrInvalidLocalRootManifest is returned for malformed, non-canonical, or
	// unsafe operator-controlled local source authority.
	ErrInvalidLocalRootManifest = errors.New("invalid local root manifest")

	// ErrInvalidReleaseManifest is returned for malformed, non-canonical, or
	// unsafe signed-release content metadata.
	ErrInvalidReleaseManifest = errors.New("invalid release manifest")

	// ErrUnknownReleaseTrustKey is returned when a release names a key outside
	// the caller's closed verification-key set.
	ErrUnknownReleaseTrustKey = errors.New("unknown release trust key")

	// ErrInvalidReleaseSignature is returned when a detached release signature
	// is malformed or does not verify against its named trust key.
	ErrInvalidReleaseSignature = errors.New("invalid release signature")

	// ErrUnexpectedReleaseTrustKey is returned when a signed release names a
	// valid but non-pinned key. Installation authority, not the bundle, selects
	// which verification key may activate a release.
	ErrUnexpectedReleaseTrustKey = errors.New("unexpected release trust key")

	// ErrInvalidReleaseStateSuccessor is returned when two sealed release
	// snapshots do not form one permitted generation transition.
	ErrInvalidReleaseStateSuccessor = errors.New("invalid release state successor")

	// ErrInvalidLocalRootManifestSuccessor is returned when two sealed local
	// root documents do not form one permitted manifest revision transition.
	ErrInvalidLocalRootManifestSuccessor = errors.New("invalid local root manifest successor")
)

const (
	InstallationDocumentVersion      = 3
	ReleaseStateVersion              = 1
	LocalRootManifestDocumentVersion = 1
	ReleaseManifestVersion           = 2

	// ReleaseRuntimeContractV1 is retained solely as the explicit identity of
	// legacy signed releases rejected by the current parser and validator. No
	// production trust or supported release used it, so there is no compatibility
	// bridge.
	ReleaseRuntimeContractV1 = "carlina-gallery.runtime.v1"

	// ReleaseRuntimeContractV2 is retained solely as the explicit identity of
	// legacy signed releases rejected by the current parser and validator. It
	// bound the database-initialize protocol but deferred the source worker.
	ReleaseRuntimeContractV2 = "carlina-gallery.runtime.v2"

	// ReleaseRuntimeContractV3 is retained only as the explicit identity of a
	// legacy signed release rejected by the current parser and validator. It
	// bound the deterministic local environment/unit renderer and
	// the hidden privileged database-initialize protocol v2: fd 3 is the exact
	// installed authority, fd 4 is the executed signed candidate, the schema
	// policy environment is strict, and the child returns only the strict DTO v2.
	// Its baseline lifecycle includes the source worker, which safely idles when
	// no database-backed source binding is schedulable.
	// It deliberately does not embed plan-specific environment or unit bytes in
	// an otherwise distributable immutable release.
	ReleaseRuntimeContractV3 = "carlina-gallery.runtime.v3"

	// ReleaseRuntimeContractV4 is a rejected previous-preview signed release/runtime
	// bridge. It adds the sealed same-origin open-vector basemap projection to
	// the deterministic environment renderer. As with v3, a release manifest
	// binds the renderer contract rather than any installation-specific rendered
	// bytes.
	ReleaseRuntimeContractV4 = "carlina-gallery.runtime.v4"

	// ReleaseRuntimeContractV5 seals the optional managed CPU component choice.
	ReleaseRuntimeContractV5 = "carlina-gallery.runtime.v5"

	ManagedCPUKeyFile = "/etc/carlina-gallery/openclip-api.key"
	ManagedCPURoot    = "/opt/carlina-gallery/local-ai"
)
