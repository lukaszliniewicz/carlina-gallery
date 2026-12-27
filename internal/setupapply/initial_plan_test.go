package setupapply

import (
	"bytes"
	"errors"
	"reflect"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

func TestBuildInitialPlanDefaultLayoutIsSealedAndCanonical(t *testing.T) {
	options := DefaultInitialOptions()
	options.PublicOrigin = "https://gallery.example.test"
	options.AllowedNextcloudOrigins = []string{"https://cloud.example.test"}
	options.ReleaseTrustKeyID = "release-key-1"
	options.ActiveKeyID = "credential-key-1"

	plan, err := BuildInitialPlan(options)
	if err != nil {
		t.Fatalf("BuildInitialPlan() error = %v", err)
	}
	wantInstallation, err := setup.SealInstallationDocument(setup.InstallationDocument{
		Version:                 setup.InstallationDocumentVersion,
		Profile:                 setup.ProfileUbuntu2404,
		MapProfile:              "disabled",
		ServiceUser:             "nc-gallery",
		ServiceGroup:            "nc-gallery",
		PostgreSQLCluster:       "16/main",
		PostgreSQLRole:          "nc-gallery",
		PostgreSQLDatabase:      "carlina_gallery",
		ReleaseRoot:             "/opt/carlina-gallery/releases",
		ReleaseTrustKeyID:       "release-key-1",
		ReleaseStateFile:        "/var/lib/carlina-gallery/setup/release-state.json",
		DataRoot:                "/srv/nc-gallery",
		ManagedOriginalsRoot:    "/srv/nc-gallery/managed-originals",
		DerivativesRoot:         "/srv/nc-gallery/derivatives",
		StagingRoot:             "/srv/nc-gallery/staging",
		QuarantineRoot:          "/srv/nc-gallery/quarantine",
		BackupRoot:              "/srv/nc-gallery/backups",
		PublicOrigin:            "https://gallery.example.test",
		ListenOrigin:            "http://127.0.0.1:8088",
		AllowedNextcloudOrigins: []string{"https://cloud.example.test"},
		LocalRootManifestFile:   "/etc/carlina-gallery/local-roots.json",
		ActiveKeyID:             "credential-key-1",
		ActiveKeyFile:           "/etc/carlina-gallery/credential.key",
		PreviousKeyManifestFile: "/etc/carlina-gallery/credential-previous-keys.json",
		EnvironmentFile:         "/etc/carlina-gallery/galleryd.env",
		UnitDirectory:           "/etc/systemd/system",
		CurrentReleaseLink:      "/opt/carlina-gallery/current",
		MediaStackRoot:          "/opt/carlina-media-stack",
		RecoveryDirectory:       "/var/lib/carlina-gallery/setup",
	})
	if err != nil {
		t.Fatalf("SealInstallationDocument() error = %v", err)
	}
	if !reflect.DeepEqual(plan.Authority.Installation, wantInstallation) {
		t.Fatalf("installation = %#v, want %#v", plan.Authority.Installation, wantInstallation)
	}
	if plan.Authority.ReleaseState.Version != setup.ReleaseStateVersion || plan.Authority.ReleaseState.Generation != 0 ||
		plan.Authority.ReleaseState.Current != nil || plan.Authority.ReleaseState.Previous != nil || plan.Authority.ReleaseState.Candidate != nil {
		t.Fatalf("release state is not sealed generation zero: %#v", plan.Authority.ReleaseState)
	}
	if plan.Authority.LocalRootManifest.Version != setup.LocalRootManifestDocumentVersion ||
		plan.Authority.LocalRootManifest.Generation != 0 || len(plan.Authority.LocalRootManifest.Roots) != 0 {
		t.Fatalf("local roots is not sealed empty generation zero: %#v", plan.Authority.LocalRootManifest)
	}

	installationBytes := mustMarshalInstallation(t, plan.Authority.Installation)
	if parsed, parseErr := setup.ParseInstallationDocument(installationBytes); parseErr != nil || !reflect.DeepEqual(parsed, plan.Authority.Installation) {
		t.Fatalf("ParseInstallationDocument() = %#v, %v", parsed, parseErr)
	}
	if !bytes.Equal(installationBytes, mustMarshalInstallation(t, plan.Authority.Installation)) {
		t.Fatal("installation bytes are not deterministic")
	}
	releaseBytes := mustMarshalReleaseState(t, plan.Authority.ReleaseState)
	if parsed, parseErr := setup.ParseReleaseState(releaseBytes); parseErr != nil || !reflect.DeepEqual(parsed, plan.Authority.ReleaseState) {
		t.Fatalf("ParseReleaseState() = %#v, %v", parsed, parseErr)
	}
	localRootsBytes := mustMarshalLocalRoots(t, plan.Authority.LocalRootManifest)
	if parsed, parseErr := setup.ParseLocalRootManifestDocument(localRootsBytes); parseErr != nil || !reflect.DeepEqual(parsed, plan.Authority.LocalRootManifest) {
		t.Fatalf("ParseLocalRootManifestDocument() = %#v, %v", parsed, parseErr)
	}
	targets, err := canonicalTargets(plan.Authority, installationAuthorityPath)
	if err != nil {
		t.Fatalf("canonicalTargets() error = %v", err)
	}
	if len(targets) != 3 || targets[0].stage != StageInstallation || targets[0].path != installationAuthorityPath ||
		targets[1].stage != StageReleaseState || targets[1].path != "/var/lib/carlina-gallery/setup/release-state.json" ||
		targets[2].stage != StageLocalRoots || targets[2].path != "/etc/carlina-gallery/local-roots.json" ||
		!bytes.Equal(targets[0].bytes, installationBytes) || !bytes.Equal(targets[1].bytes, releaseBytes) || !bytes.Equal(targets[2].bytes, localRootsBytes) {
		t.Fatalf("canonical targets = %#v", targets)
	}
}

func TestBuildInitialPlanSealsOpenVectorAuthorityWithoutCallerAliasing(t *testing.T) {
	bounds := [4]float64{14, 48, 25, 55}
	minimum, maximum := 3.0, 18.0
	profile := &config.OpenVectorMapConfig{
		StylePath: "/maps/open/style.json", Attribution: "Open data contributors", AttributionURL: "https://example.test/credits",
		Center: [2]float64{19.5, 50.1}, InitialZoom: 6.5, Bounds: &bounds, MinZoom: &minimum, MaxZoom: &maximum,
	}
	plan, err := BuildInitialPlan(InitialOptions{
		PublicOrigin: "https://gallery.example.test", ReleaseTrustKeyID: "release-key-1", ActiveKeyID: "credential-key-1",
		MapProfile: "open-vector", MapOpenVector: profile,
	})
	if err != nil {
		t.Fatal(err)
	}
	profile.StylePath, profile.Bounds[0] = "/mutated/style.json", 0
	got := plan.Authority.Installation.MapOpenVector
	if plan.Authority.Installation.MapProfile != "open-vector" || got == nil || got.StylePath != "/maps/open/style.json" || got.Bounds == nil || got.Bounds[0] != 14 {
		t.Fatalf("sealed map authority = %#v", got)
	}
	if _, err := setup.MarshalInstallationDocument(plan.Authority.Installation); err != nil {
		t.Fatalf("sealed map authority became invalid: %v", err)
	}
}

func TestBuildInitialPlanAcceptsExplicitWSLLinuxDataAndListen(t *testing.T) {
	plan, err := BuildInitialPlan(InitialOptions{
		Profile:                 setup.ProfileWSL2,
		DataRoot:                "/srv/nc-gallery-wsl",
		PublicOrigin:            "https://gallery.example.test",
		ListenOrigin:            "http://127.0.0.1:8097",
		AllowedNextcloudOrigins: []string{"https://cloud-a.example.test", "https://cloud-z.example.test"},
		ReleaseTrustKeyID:       "release-wsl-key",
		ActiveKeyID:             "credential-wsl-key",
	})
	if err != nil {
		t.Fatalf("BuildInitialPlan() error = %v", err)
	}
	installation := plan.Authority.Installation
	if installation.Profile != setup.ProfileWSL2 || installation.DataRoot != "/srv/nc-gallery-wsl" ||
		installation.ListenOrigin != "http://127.0.0.1:8097" || installation.ManagedOriginalsRoot != "/srv/nc-gallery-wsl/managed-originals" ||
		installation.BackupRoot != "/srv/nc-gallery-wsl/backups" {
		t.Fatalf("explicit plan installation = %#v", installation)
	}
	if !reflect.DeepEqual(installation.AllowedNextcloudOrigins, []string{"https://cloud-a.example.test", "https://cloud-z.example.test"}) {
		t.Fatalf("allowlist = %#v", installation.AllowedNextcloudOrigins)
	}
}

func TestBuildInitialPlanRejectsNoncanonicalOrInvalidOptions(t *testing.T) {
	base := func() InitialOptions {
		return InitialOptions{
			Profile:                 setup.ProfileUbuntu2404,
			DataRoot:                "/srv/nc-gallery",
			PublicOrigin:            "https://gallery.example.test",
			ListenOrigin:            "http://127.0.0.1:8088",
			AllowedNextcloudOrigins: []string{"https://cloud.example.test"},
			ReleaseTrustKeyID:       "release-key-1",
			ActiveKeyID:             "credential-key-1",
		}
	}
	for _, test := range []struct {
		name   string
		mutate func(*InitialOptions)
	}{
		{"unsupported profile", func(value *InitialOptions) { value.Profile = setup.Profile("other") }},
		{"relative data root", func(value *InitialOptions) { value.DataRoot = "relative/photos" }},
		{"noncanonical data root", func(value *InitialOptions) { value.DataRoot = "/srv/nc-gallery/../other" }},
		{"data root overlaps fixed configuration", func(value *InitialOptions) { value.DataRoot = "/etc/carlina-gallery" }},
		{"invalid public origin", func(value *InitialOptions) { value.PublicOrigin = "https://gallery.example.test/path" }},
		{"invalid listen origin", func(value *InitialOptions) { value.ListenOrigin = "http://127.0.0.1:8088/path" }},
		{"missing release trust key id", func(value *InitialOptions) { value.ReleaseTrustKeyID = "" }},
		{"invalid release trust key id", func(value *InitialOptions) { value.ReleaseTrustKeyID = "release key" }},
		{"missing active key id", func(value *InitialOptions) { value.ActiveKeyID = "" }},
		{"invalid active key id", func(value *InitialOptions) { value.ActiveKeyID = "active/key" }},
		{"unsorted nextcloud origins", func(value *InitialOptions) {
			value.AllowedNextcloudOrigins = []string{"https://z.example.test", "https://a.example.test"}
		}},
		{"duplicate nextcloud origins", func(value *InitialOptions) {
			value.AllowedNextcloudOrigins = []string{"https://cloud.example.test", "https://cloud.example.test"}
		}},
		{"open-vector without profile", func(value *InitialOptions) { value.MapOpenVector = &config.OpenVectorMapConfig{} }},
		{"unsupported map profile", func(value *InitialOptions) { value.MapProfile = "local-fixture" }},
		{"incomplete open-vector", func(value *InitialOptions) { value.MapProfile = "open-vector" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			options := base()
			test.mutate(&options)
			_, err := BuildInitialPlan(options)
			if !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("BuildInitialPlan() error = %v, want invalid input", err)
			}
		})
	}
}

func TestDefaultInitialOptionsLeaveOperatorIdentityRequired(t *testing.T) {
	_, err := BuildInitialPlan(DefaultInitialOptions())
	if !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("BuildInitialPlan(DefaultInitialOptions()) error = %v, want invalid input", err)
	}
}

func TestBuildInitialPlanCopiesCallerOriginsAndRepeatsDeterministically(t *testing.T) {
	origins := []string{"https://cloud.example.test"}
	options := InitialOptions{
		PublicOrigin:            "https://gallery.example.test",
		AllowedNextcloudOrigins: origins,
		ReleaseTrustKeyID:       "release-key-1",
		ActiveKeyID:             "credential-key-1",
	}
	first, err := BuildInitialPlan(options)
	if err != nil {
		t.Fatalf("first BuildInitialPlan() error = %v", err)
	}
	firstInstallationBytes := mustMarshalInstallation(t, first.Authority.Installation)
	firstReleaseBytes := mustMarshalReleaseState(t, first.Authority.ReleaseState)
	firstLocalRootsBytes := mustMarshalLocalRoots(t, first.Authority.LocalRootManifest)
	origins[0] = "https://mutated.example.test"
	if got := first.Authority.Installation.AllowedNextcloudOrigins[0]; got != "https://cloud.example.test" {
		t.Fatalf("plan shared caller origins: %q", got)
	}
	first.Authority.Installation.AllowedNextcloudOrigins[0] = "https://plan-mutated.example.test"
	if got := origins[0]; got != "https://mutated.example.test" {
		t.Fatalf("caller origins shared plan: %q", got)
	}

	options.AllowedNextcloudOrigins = []string{"https://cloud.example.test"}
	second, err := BuildInitialPlan(options)
	if err != nil {
		t.Fatalf("second BuildInitialPlan() error = %v", err)
	}
	if !bytes.Equal(mustMarshalInstallation(t, second.Authority.Installation), firstInstallationBytes) ||
		!bytes.Equal(mustMarshalReleaseState(t, second.Authority.ReleaseState), firstReleaseBytes) ||
		!bytes.Equal(mustMarshalLocalRoots(t, second.Authority.LocalRootManifest), firstLocalRootsBytes) {
		t.Fatal("repeat build is not deterministic")
	}
}

func mustMarshalInstallation(t *testing.T, document setup.InstallationDocument) []byte {
	t.Helper()
	encoded, err := setup.MarshalInstallationDocument(document)
	if err != nil {
		t.Fatalf("MarshalInstallationDocument() error = %v", err)
	}
	return encoded
}

func mustMarshalReleaseState(t *testing.T, state setup.ReleaseState) []byte {
	t.Helper()
	encoded, err := setup.MarshalReleaseState(state)
	if err != nil {
		t.Fatalf("MarshalReleaseState() error = %v", err)
	}
	return encoded
}

func mustMarshalLocalRoots(t *testing.T, document setup.LocalRootManifestDocument) []byte {
	t.Helper()
	encoded, err := setup.MarshalLocalRootManifestDocument(document)
	if err != nil {
		t.Fatalf("MarshalLocalRootManifestDocument() error = %v", err)
	}
	return encoded
}
