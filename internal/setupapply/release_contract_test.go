package setupapply

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sort"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimecontract"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

func TestValidateReleaseRuntimePayloadManifestRequiresDistributableRuntimeContract(t *testing.T) {
	plan := releaseContractPlan(t)
	manifest := releaseContractManifest(t, plan)
	if err := ValidateReleaseRuntimePayloadManifest(plan, manifest); err != nil {
		t.Fatalf("ValidateReleaseRuntimePayloadManifest() error = %v", err)
	}
	for _, test := range []struct {
		name   string
		mutate func(*setup.ReleaseManifest)
	}{
		{name: "missing galleryd", mutate: func(manifest *setup.ReleaseManifest) { removeReleaseEntry(manifest, "galleryd") }},
		{name: "wrong galleryd mode", mutate: func(manifest *setup.ReleaseManifest) { setReleaseMode(manifest, "galleryd", 0o644) }},
		{name: "missing web", mutate: func(manifest *setup.ReleaseManifest) { removeReleaseEntry(manifest, "web/index.html") }},
		{name: "wrong web mode", mutate: func(manifest *setup.ReleaseManifest) { setReleaseMode(manifest, "web/index.html", 0o755) }},
		{name: "missing media builder", mutate: func(manifest *setup.ReleaseManifest) { removeReleaseEntry(manifest, "scripts/build-media-stack.sh") }},
		{name: "media builder wrong mode", mutate: func(manifest *setup.ReleaseManifest) { setReleaseMode(manifest, "scripts/build-media-stack.sh", 0o644) }},
		{name: "media builder empty", mutate: func(manifest *setup.ReleaseManifest) { setReleaseLength(manifest, "scripts/build-media-stack.sh", 0) }},
		{name: "missing vips wrapper", mutate: func(manifest *setup.ReleaseManifest) { removeReleaseEntry(manifest, "scripts/carlina-vips") }},
		{name: "vips wrapper wrong mode", mutate: func(manifest *setup.ReleaseManifest) { setReleaseMode(manifest, "scripts/carlina-vips", 0o644) }},
		{name: "missing vipsheader wrapper", mutate: func(manifest *setup.ReleaseManifest) { removeReleaseEntry(manifest, "scripts/carlina-vipsheader") }},
		{name: "vipsheader wrapper empty", mutate: func(manifest *setup.ReleaseManifest) { setReleaseLength(manifest, "scripts/carlina-vipsheader", 0) }},
		{name: "missing libraw capabilities source", mutate: func(manifest *setup.ReleaseManifest) { removeReleaseEntry(manifest, "scripts/libraw-capabilities.cpp") }},
		{name: "libraw capabilities wrong mode", mutate: func(manifest *setup.ReleaseManifest) {
			setReleaseMode(manifest, "scripts/libraw-capabilities.cpp", 0o755)
		}},
		{name: "libraw capabilities empty", mutate: func(manifest *setup.ReleaseManifest) {
			setReleaseLength(manifest, "scripts/libraw-capabilities.cpp", 0)
		}},
		{name: "missing inspection header source", mutate: func(manifest *setup.ReleaseManifest) {
			removeReleaseEntry(manifest, "scripts/vipsheader-fields.c")
		}},
		{name: "inspection header source wrong mode", mutate: func(manifest *setup.ReleaseManifest) {
			setReleaseMode(manifest, "scripts/vipsheader-fields.c", 0o755)
		}},
		{name: "inspection header source empty", mutate: func(manifest *setup.ReleaseManifest) {
			setReleaseLength(manifest, "scripts/vipsheader-fields.c", 0)
		}},
		{name: "wrong runtime contract", mutate: func(manifest *setup.ReleaseManifest) { manifest.RuntimeContract = "other" }},
		{name: "wrong media stack identity", mutate: func(manifest *setup.ReleaseManifest) { manifest.MediaStackIdentity = "other-stack" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			bad := manifest
			bad.Files = append([]setup.ReleaseFileEntry(nil), manifest.Files...)
			test.mutate(&bad)
			if err := ValidateReleaseRuntimePayloadManifest(plan, bad); !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("ValidateReleaseRuntimePayloadManifest() error = %v", err)
			}
		})
	}
}

func TestValidateReleaseRuntimePayloadManifestDoesNotRequireSignedUnitFiles(t *testing.T) {
	plan := releaseContractPlan(t)
	manifest := releaseContractManifest(t, plan)
	for _, entry := range manifest.Files {
		if strings.HasPrefix(entry.Path, "deploy/systemd/") {
			t.Fatalf("fixture retained plan-specific unit payload %q", entry.Path)
		}
	}
	if err := ValidateReleaseRuntimePayloadManifest(plan, manifest); err != nil {
		t.Fatalf("unit-free distributable manifest rejected: %v", err)
	}
}

func TestValidateReleaseRuntimePayloadManifestRejectsInvalidPlan(t *testing.T) {
	plan := releaseContractPlan(t)
	manifest := releaseContractManifest(t, plan)
	plan.Authority.Installation.Digest = strings.Repeat("0", 64)
	if err := ValidateReleaseRuntimePayloadManifest(plan, manifest); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("ValidateReleaseRuntimePayloadManifest() error = %v", err)
	}
}

func TestValidateReleaseRuntimePayloadManifestRejectsSealedButUnrenderablePlan(t *testing.T) {
	plan := releaseContractPlan(t)
	manifest := releaseContractManifest(t, plan)
	document := plan.Authority.Installation
	document.DataRoot = "/srv/nc gallery"
	document.ManagedOriginalsRoot = "/srv/nc gallery/managed-originals"
	document.DerivativesRoot = "/srv/nc gallery/derivatives"
	document.StagingRoot = "/srv/nc gallery/staging"
	document.QuarantineRoot = "/srv/nc gallery/quarantine"
	document.BackupRoot = "/srv/nc gallery/backups"
	sealed, err := setup.SealInstallationDocument(document)
	if err != nil {
		t.Fatalf("SealInstallationDocument() error = %v", err)
	}
	plan.Authority.Installation = sealed
	if err := ValidateReleaseRuntimePayloadManifest(plan, manifest); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("ValidateReleaseRuntimePayloadManifest() error = %v", err)
	}
}

func removeReleaseEntry(manifest *setup.ReleaseManifest, wanted string) {
	for index, entry := range manifest.Files {
		if entry.Path == wanted {
			manifest.Files = append(manifest.Files[:index], manifest.Files[index+1:]...)
			return
		}
	}
}

func setReleaseMode(manifest *setup.ReleaseManifest, wanted string, mode uint32) {
	for index := range manifest.Files {
		if manifest.Files[index].Path == wanted {
			manifest.Files[index].Mode = mode
			return
		}
	}
}

func setReleaseLength(manifest *setup.ReleaseManifest, wanted string, length int64) {
	for index := range manifest.Files {
		if manifest.Files[index].Path == wanted {
			manifest.Files[index].Length = length
			return
		}
	}
}

func releaseContractPlan(t *testing.T) InitialPlan {
	t.Helper()
	plan, err := BuildInitialPlan(InitialOptions{
		PublicOrigin:            "https://gallery.example.test",
		AllowedNextcloudOrigins: []string{"https://cloud.example.test"},
		ReleaseTrustKeyID:       "release-key-1",
		ActiveKeyID:             "credential-key-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func releaseContractManifest(t *testing.T, plan InitialPlan) setup.ReleaseManifest {
	t.Helper()
	files := []setup.ReleaseFileEntry{
		releaseContractEntry("galleryd", 0o755, []byte("gallery release payload\n")),
		releaseContractEntry("scripts/build-media-stack.sh", 0o755, []byte("#!/bin/bash\nexit 0\n")),
		releaseContractEntry("scripts/carlina-vips", 0o755, []byte("#!/bin/bash\nexit 0\n")),
		releaseContractEntry("scripts/carlina-vipsheader", 0o755, []byte("#!/bin/bash\nexit 0\n")),
		releaseContractEntry("scripts/libraw-capabilities.cpp", 0o644, []byte("int main() { return 0; }\n")),
		releaseContractEntry("scripts/vipsheader-fields.c", 0o644, []byte("int main() { return 0; }\n")),
		releaseContractEntry("web/index.html", 0o644, []byte("<!doctype html>\n")),
	}
	sort.Slice(files, func(first, second int) bool { return files[first].Path < files[second].Path })
	manifest, err := setup.SealReleaseManifest(setup.ReleaseManifest{
		Version: setup.ReleaseManifestVersion, KeyID: plan.Authority.Installation.ReleaseTrustKeyID,
		Revision: strings.Repeat("a", 40), SchemaMin: 1, SchemaMax: 3, MediaStackIdentity: runtimecontract.MediaStackIdentity,
		RuntimeContract: setup.ReleaseRuntimeContractV5, Files: files,
	})
	if err != nil {
		t.Fatal(err)
	}
	return manifest
}

func releaseContractEntry(path string, mode uint32, contents []byte) setup.ReleaseFileEntry {
	digest := sha256.Sum256(contents)
	return setup.ReleaseFileEntry{Path: path, Mode: mode, Length: int64(len(contents)), SHA256: hex.EncodeToString(digest[:])}
}
