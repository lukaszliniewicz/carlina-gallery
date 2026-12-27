package setupapply

import (
	"path/filepath"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

const (
	defaultInitialDataRoot     = "/srv/nc-gallery"
	defaultInitialListenOrigin = "http://127.0.0.1:8088"

	initialReleaseRoot        = "/opt/carlina-gallery/releases"
	initialCurrentReleaseLink = "/opt/carlina-gallery/current"
	initialMediaStackRoot     = "/opt/carlina-media-stack"
	initialRecoveryDirectory  = "/var/lib/carlina-gallery/setup"
	initialUnitDirectory      = "/etc/systemd/system"
	initialConfigurationDir   = "/etc/carlina-gallery"
	installationAuthorityPath = initialConfigurationDir + "/setup.json"
	setupLockPath             = "/run/carlina-gallery/setup.lock"

	initialReleaseStateFile        = initialRecoveryDirectory + "/release-state.json"
	initialLocalRootManifestFile   = initialConfigurationDir + "/local-roots.json"
	initialActiveKeyFile           = initialConfigurationDir + "/credential.key"
	initialPreviousKeyManifestFile = initialConfigurationDir + "/credential-previous-keys.json"
	initialEnvironmentFile         = initialConfigurationDir + "/galleryd.env"
)

// InitialOptions contains the deliberate, non-secret choices that must exist
// before first setup authority is persisted. PublicOrigin and both key IDs are
// intentionally required: setup must not invent a network identity or a trust
// identity. Empty Profile, DataRoot, and ListenOrigin select the supported
// defaults; all other values are passed verbatim to setup sealing.
type InitialOptions struct {
	LocalAI                 bool
	Profile                 setup.Profile
	DataRoot                string
	PublicOrigin            string
	ListenOrigin            string
	AllowedNextcloudOrigins []string
	ReleaseTrustKeyID       string
	ActiveKeyID             string
	MapProfile              string
	MapOpenVector           *config.OpenVectorMapConfig
}

// InitialPlan is a fully sealed, host-neutral initial authority plan. Calling
// BuildInitialPlan does not read the host, materialize key bytes, or mutate
// any state; Apply is deliberately a separate protected operation.
type InitialPlan struct {
	Authority Input
}

// DefaultInitialOptions returns only the supported non-sensitive defaults.
// The caller must still select the public origin and both trust/key IDs.
func DefaultInitialOptions() InitialOptions {
	return InitialOptions{
		Profile:                 setup.ProfileUbuntu2404,
		DataRoot:                defaultInitialDataRoot,
		ListenOrigin:            defaultInitialListenOrigin,
		AllowedNextcloudOrigins: []string{},
		MapProfile:              "disabled",
	}
}

// BuildInitialPlan seals the exact generation-zero installation, release, and
// local-root authorities for the one supported layout. It intentionally does
// not normalize caller input: setup sealing rejects noncanonical paths,
// origins, identifiers, or origin ordering rather than silently changing the
// operator's request.
func BuildInitialPlan(options InitialOptions) (InitialPlan, error) {
	defaults := DefaultInitialOptions()
	if options.Profile == "" {
		options.Profile = defaults.Profile
	}
	if options.DataRoot == "" {
		options.DataRoot = defaults.DataRoot
	}
	if options.ListenOrigin == "" {
		options.ListenOrigin = defaults.ListenOrigin
	}
	if options.MapProfile == "" {
		options.MapProfile = defaults.MapProfile
	}

	// A non-nil empty slice is a deliberate canonical declaration that no
	// Nextcloud origins are allowlisted initially. It also prevents later caller
	// mutation from altering the sealed plan's backing array.
	allowedOrigins := make([]string, len(options.AllowedNextcloudOrigins))
	copy(allowedOrigins, options.AllowedNextcloudOrigins)

	installation, err := setup.SealInstallationDocument(setup.InstallationDocument{
		LocalAI: options.LocalAI, Version: setup.InstallationDocumentVersion,
		Profile:                 options.Profile,
		ServiceUser:             "nc-gallery",
		ServiceGroup:            "nc-gallery",
		PostgreSQLCluster:       "16/main",
		PostgreSQLRole:          "nc-gallery",
		PostgreSQLDatabase:      "carlina_gallery",
		ReleaseRoot:             initialReleaseRoot,
		ReleaseTrustKeyID:       options.ReleaseTrustKeyID,
		ReleaseStateFile:        initialReleaseStateFile,
		DataRoot:                options.DataRoot,
		ManagedOriginalsRoot:    filepath.Join(options.DataRoot, "managed-originals"),
		DerivativesRoot:         filepath.Join(options.DataRoot, "derivatives"),
		StagingRoot:             filepath.Join(options.DataRoot, "staging"),
		QuarantineRoot:          filepath.Join(options.DataRoot, "quarantine"),
		BackupRoot:              filepath.Join(options.DataRoot, "backups"),
		PublicOrigin:            options.PublicOrigin,
		ListenOrigin:            options.ListenOrigin,
		AllowedNextcloudOrigins: allowedOrigins,
		LocalRootManifestFile:   initialLocalRootManifestFile,
		ActiveKeyID:             options.ActiveKeyID,
		ActiveKeyFile:           initialActiveKeyFile,
		PreviousKeyManifestFile: initialPreviousKeyManifestFile,
		EnvironmentFile:         initialEnvironmentFile,
		UnitDirectory:           initialUnitDirectory,
		CurrentReleaseLink:      initialCurrentReleaseLink,
		MediaStackRoot:          initialMediaStackRoot,
		RecoveryDirectory:       initialRecoveryDirectory,
		MapProfile:              options.MapProfile,
		MapOpenVector:           options.MapOpenVector,
	})
	if err != nil {
		return InitialPlan{}, ErrInvalidInput
	}
	releaseState, err := setup.SealReleaseState(setup.ReleaseState{
		Version:    setup.ReleaseStateVersion,
		Generation: 0,
	})
	if err != nil {
		return InitialPlan{}, ErrInvalidInput
	}
	localRoots, err := setup.SealLocalRootManifestDocument(setup.LocalRootManifestDocument{
		Version:    setup.LocalRootManifestDocumentVersion,
		Generation: 0,
		Roots:      []setup.LocalRootEntry{},
	})
	if err != nil {
		return InitialPlan{}, ErrInvalidInput
	}
	return InitialPlan{Authority: Input{
		Installation:      installation,
		ReleaseState:      releaseState,
		LocalRootManifest: localRoots,
	}}, nil
}
