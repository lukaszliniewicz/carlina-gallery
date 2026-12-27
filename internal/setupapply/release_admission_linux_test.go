//go:build linux

package setupapply

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimecontract"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

func TestAdmitInitialReleaseWithEphemeralTrustIsReadOnly(t *testing.T) {
	plan, bundle, manifest, private, trust := initialReleaseAdmissionFixture(t)
	before := releaseAdmissionTreeSnapshot(t, bundle)
	result, err := admitInitialReleaseWithTrust(context.Background(), plan, bundle, trust)
	if err != nil || result != (InitialReleaseAdmissionResult{Status: InitialReleaseAdmissionStatusAdmitted}) {
		t.Fatalf("admission result/error = %#v, %v", result, err)
	}
	if got := releaseAdmissionTreeSnapshot(t, bundle); got != before {
		t.Fatalf("read-only admission changed bundle: before=%q after=%q", before, got)
	}
	if _, err := os.Stat(plan.Authority.Installation.ReleaseRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("admission created release root: %v", err)
	}
	if _, err := os.Stat(plan.Authority.Installation.ReleaseStateFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("admission created release state: %v", err)
	}
	if manifest.Revision == "" || len(private) != ed25519.PrivateKeySize {
		t.Fatal("fixture did not retain expected private test material")
	}
}

func TestAdmitInitialReleaseProductionTrustReachesCandidateValidation(t *testing.T) {
	plan, _, _, _, _ := initialReleaseAdmissionFixture(t)
	if _, err := AdmitInitialRelease(context.Background(), plan, "/definitely-not-a-carlina-release"); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("production admission error = %v, want ErrUnsafe after candidate validation", err)
	}
}

func TestBuildInitialPlanFromAdmittedReleaseDerivesPinnedKeyOnlyFromVerifiedManifest(t *testing.T) {
	_, bundle, manifest, _, trust := initialReleaseAdmissionFixture(t)
	options := InitialOptions{PublicOrigin: "https://gallery.example.test", ActiveKeyID: "credential-test-key"}
	plan, result, err := buildInitialPlanFromAdmittedReleaseWithTrust(context.Background(), options, bundle, trust)
	if err != nil || result.Status != InitialReleaseAdmissionStatusAdmitted || plan.Authority.Installation.ReleaseTrustKeyID != manifest.KeyID {
		t.Fatalf("derived plan/result/error = %#v/%#v/%v", plan, result, err)
	}
	options.ReleaseTrustKeyID = "operator-selected-key"
	if _, _, err := buildInitialPlanFromAdmittedReleaseWithTrust(context.Background(), options, bundle, trust); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("operator-selected release key error = %v, want ErrInvalidInput", err)
	}
	invalidOptions := InitialOptions{PublicOrigin: "https://gallery.example.test/path", ActiveKeyID: "credential-test-key"}
	if _, _, err := buildInitialPlanFromAdmittedReleaseWithTrust(context.Background(), invalidOptions, "/not-opened-before-trust", map[string]ed25519.PublicKey{}); !errors.Is(err, ErrReleaseTrustUnavailable) {
		t.Fatalf("empty trust before plan error = %v, want ErrReleaseTrustUnavailable", err)
	}
}

func TestBuildInitialPlanFromAdmittedReleasePrevalidatesBeforePlatformAdmission(t *testing.T) {
	base := InitialOptions{
		PublicOrigin: "https://gallery.example.test",
		ActiveKeyID:  "credential-test-key",
	}
	trust := map[string]ed25519.PublicKey{"release-test-key": make(ed25519.PublicKey, ed25519.PublicKeySize)}
	for _, test := range []struct {
		name    string
		options InitialOptions
		dir     string
	}{
		{name: "invalid public origin", options: InitialOptions{PublicOrigin: "https://gallery.example.test/path", ActiveKeyID: base.ActiveKeyID}, dir: "/tmp/release"},
		{name: "invalid listen origin", options: InitialOptions{PublicOrigin: base.PublicOrigin, ListenOrigin: "http://127.0.0.1:8088/path", ActiveKeyID: base.ActiveKeyID}, dir: "/tmp/release"},
		{name: "unsupported profile", options: InitialOptions{Profile: setup.Profile("other"), PublicOrigin: base.PublicOrigin, ActiveKeyID: base.ActiveKeyID}, dir: "/tmp/release"},
		{name: "invalid active key", options: InitialOptions{PublicOrigin: base.PublicOrigin, ActiveKeyID: "active/key"}, dir: "/tmp/release"},
		{name: "operator release key", options: InitialOptions{PublicOrigin: base.PublicOrigin, ReleaseTrustKeyID: "operator-choice", ActiveKeyID: base.ActiveKeyID}, dir: "/tmp/release"},
		{name: "default data root overlap", options: base, dir: "/srv/nc-gallery/candidate"},
		{name: "selected data root overlap", options: InitialOptions{DataRoot: "/tmp/carlina-data", PublicOrigin: base.PublicOrigin, ActiveKeyID: base.ActiveKeyID}, dir: "/tmp/carlina-data/candidate"},
		{name: "fixed release root overlap", options: base, dir: "/opt/carlina-gallery/releases/candidate"},
		{name: "fixed authority root overlap", options: base, dir: "/etc/carlina-gallery/candidate"},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			_, _, err := buildInitialPlanFromAdmittedReleaseWithTrustAndAdmission(context.Background(), test.options, test.dir, trust, func(context.Context, InitialOptions, string, map[string]ed25519.PublicKey) (InitialPlan, InitialReleaseAdmissionResult, error) {
				calls++
				return InitialPlan{}, InitialReleaseAdmissionResult{}, ErrUnavailable
			})
			if !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("preflight error = %v, want ErrInvalidInput", err)
			}
			if calls != 0 {
				t.Fatalf("platform admission calls = %d, want 0", calls)
			}
		})
	}

	calls := 0
	_, _, err := buildInitialPlanFromAdmittedReleaseWithTrustAndAdmission(context.Background(), InitialOptions{PublicOrigin: "https://gallery.example.test/path", ActiveKeyID: base.ActiveKeyID}, "/tmp/release", map[string]ed25519.PublicKey{}, func(context.Context, InitialOptions, string, map[string]ed25519.PublicKey) (InitialPlan, InitialReleaseAdmissionResult, error) {
		calls++
		return InitialPlan{}, InitialReleaseAdmissionResult{}, ErrUnavailable
	})
	if !errors.Is(err, ErrReleaseTrustUnavailable) || calls != 0 {
		t.Fatalf("empty trust result/calls = %v/%d, want ErrReleaseTrustUnavailable/0", err, calls)
	}
}

func TestAdmitInitialReleaseRejectsInvalidCandidates(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*testing.T, InitialPlan, string, setup.ReleaseManifest, ed25519.PrivateKey)
		want   error
	}{
		{name: "signature", mutate: func(t *testing.T, _ InitialPlan, bundle string, _ setup.ReleaseManifest, _ ed25519.PrivateKey) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(bundle, setup.ReleaseManifestSignatureFilename), make([]byte, ed25519.SignatureSize), 0o644); err != nil {
				t.Fatal(err)
			}
		}, want: ErrConflict},
		{name: "payload digest", mutate: func(t *testing.T, _ InitialPlan, bundle string, _ setup.ReleaseManifest, _ ed25519.PrivateKey) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(bundle, releaseGallerydPath), []byte("tamper!\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}, want: ErrConflict},
		{name: "extra path", mutate: func(t *testing.T, _ InitialPlan, bundle string, _ setup.ReleaseManifest, _ ed25519.PrivateKey) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(bundle, "unexpected"), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, want: ErrConflict},
		{name: "symlink", mutate: func(t *testing.T, _ InitialPlan, bundle string, _ setup.ReleaseManifest, _ ed25519.PrivateKey) {
			t.Helper()
			if err := os.Symlink(releaseGallerydPath, filepath.Join(bundle, "linked")); err != nil {
				t.Fatal(err)
			}
		}, want: ErrUnsafe},
		{name: "special file", mutate: func(t *testing.T, _ InitialPlan, bundle string, _ setup.ReleaseManifest, _ ed25519.PrivateKey) {
			t.Helper()
			if err := unix.Mkfifo(filepath.Join(bundle, "pipe"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, want: ErrUnsafe},
		{name: "schema range", mutate: func(t *testing.T, _ InitialPlan, bundle string, manifest setup.ReleaseManifest, private ed25519.PrivateKey) {
			t.Helper()
			manifest.SchemaMin, manifest.SchemaMax = 15, 15
			rewriteInitialAdmissionEnvelope(t, bundle, manifest, private)
		}, want: ErrConflict},
		{name: "media contract", mutate: func(t *testing.T, _ InitialPlan, bundle string, manifest setup.ReleaseManifest, private ed25519.PrivateKey) {
			t.Helper()
			manifest.MediaStackIdentity = "unqualified-media-stack"
			rewriteInitialAdmissionEnvelope(t, bundle, manifest, private)
		}, want: ErrConflict},
		{name: "legacy runtime contract", mutate: func(t *testing.T, _ InitialPlan, bundle string, manifest setup.ReleaseManifest, private ed25519.PrivateKey) {
			t.Helper()
			encoded, err := setup.MarshalReleaseManifest(manifest)
			if err != nil {
				t.Fatal(err)
			}
			legacy := bytes.Replace(encoded, []byte(setup.ReleaseRuntimeContractV5), []byte(setup.ReleaseRuntimeContractV3), 1)
			if bytes.Equal(legacy, encoded) {
				t.Fatal("fixture did not contain v5 runtime contract")
			}
			if err := os.WriteFile(filepath.Join(bundle, setup.ReleaseManifestFilename), legacy, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bundle, setup.ReleaseManifestSignatureFilename), ed25519.Sign(private, legacy), 0o644); err != nil {
				t.Fatal(err)
			}
		}, want: ErrConflict},
		{name: "pinned key selection", mutate: func(t *testing.T, plan InitialPlan, bundle string, manifest setup.ReleaseManifest, private ed25519.PrivateKey) {
			t.Helper()
			manifest.KeyID = "other-release-key"
			rewriteInitialAdmissionEnvelope(t, bundle, manifest, private)
			if plan.Authority.Installation.ReleaseTrustKeyID == manifest.KeyID {
				t.Fatal("fixture no longer proves sealed key selection")
			}
		}, want: ErrConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan, bundle, manifest, private, trust := initialReleaseAdmissionFixture(t)
			test.mutate(t, plan, bundle, manifest, private)
			if _, err := admitInitialReleaseWithTrust(context.Background(), plan, bundle, trust); !errors.Is(err, test.want) {
				t.Fatalf("admission error = %v, want %v", err, test.want)
			}
		})
	}
}

func TestAdmitInitialReleaseRejectsExcessDirectoryEntries(t *testing.T) {
	plan, bundle, _, _, trust := initialReleaseAdmissionFixture(t)
	for index := 0; index < publishSourceDirectoryReadBatch+1; index++ {
		name := filepath.Join(bundle, "excess-"+strconv.Itoa(index))
		if err := os.WriteFile(name, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := admitInitialReleaseWithTrust(context.Background(), plan, bundle, trust); !errors.Is(err, ErrConflict) {
		t.Fatalf("excess-entry admission error = %v, want ErrConflict", err)
	}
}

func TestAdmitInitialReleaseAcceptsValidInventoryAcrossReadBatches(t *testing.T) {
	plan, bundle, manifest, private, trust := initialReleaseAdmissionFixture(t)
	assets := filepath.Join(bundle, "web", "batch")
	if err := os.Mkdir(assets, 0o755); err != nil {
		t.Fatal(err)
	}
	for index := 0; index < publishSourceDirectoryReadBatch+1; index++ {
		name := "asset-" + strconv.Itoa(index) + ".js"
		contents := []byte("export const batch = " + strconv.Itoa(index) + ";\n")
		if err := os.WriteFile(filepath.Join(assets, name), contents, 0o644); err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(contents)
		manifest.Files = append(manifest.Files, setup.ReleaseFileEntry{
			Path: "web/batch/" + name, Mode: 0o644, Length: int64(len(contents)), SHA256: hex.EncodeToString(digest[:]),
		})
	}
	sort.Slice(manifest.Files, func(first, second int) bool { return manifest.Files[first].Path < manifest.Files[second].Path })
	rewriteInitialAdmissionEnvelope(t, bundle, manifest, private)
	result, err := admitInitialReleaseWithTrust(context.Background(), plan, bundle, trust)
	if err != nil || result.Status != InitialReleaseAdmissionStatusAdmitted {
		t.Fatalf("batched valid admission result/error = %#v/%v", result, err)
	}
}

func TestAdmitInitialReleaseRejectsInvalidPathAndCancelledContextWithoutOpeningBundle(t *testing.T) {
	plan, bundle, _, _, trust := initialReleaseAdmissionFixture(t)
	for _, directory := range []string{"relative", "/", plan.Authority.Installation.DataRoot, plan.Authority.Installation.ReleaseRoot} {
		if _, err := admitInitialReleaseWithTrust(context.Background(), plan, directory, trust); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("directory %q error = %v, want ErrInvalidInput", directory, err)
		}
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := admitInitialReleaseWithTrust(cancelled, plan, bundle, trust); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("cancelled admission error = %v, want ErrUnavailable", err)
	}
}

func initialReleaseAdmissionFixture(t *testing.T) (InitialPlan, string, setup.ReleaseManifest, ed25519.PrivateKey, map[string]ed25519.PublicKey) {
	t.Helper()
	migrations, err := database.LoadMigrations()
	if err != nil || len(migrations) == 0 {
		t.Fatalf("load migration inventory: %v", err)
	}
	latest := migrations[len(migrations)-1].Version
	if latest < 1 || latest > int64(^uint32(0)) {
		t.Fatalf("invalid latest migration version: %d", latest)
	}
	latestSchema := uint32(latest)
	plan, err := BuildInitialPlan(InitialOptions{
		PublicOrigin:      "https://gallery.example.test",
		ReleaseTrustKeyID: "release-test-key",
		ActiveKeyID:       "credential-test-key",
	})
	if err != nil {
		t.Fatal(err)
	}
	entries := releaseFixtureEntries()
	sort.Slice(entries, func(first, second int) bool { return entries[first].Path < entries[second].Path })
	manifest, err := setup.SealReleaseManifest(setup.ReleaseManifest{
		Version:            setup.ReleaseManifestVersion,
		KeyID:              plan.Authority.Installation.ReleaseTrustKeyID,
		Revision:           strings.Repeat("a", 40),
		SchemaMin:          17,
		SchemaMax:          latestSchema,
		MediaStackIdentity: runtimecontract.MediaStackIdentity,
		RuntimeContract:    setup.ReleaseRuntimeContractV5,
		Files:              entries,
	})
	if err != nil {
		t.Fatal(err)
	}
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := setup.MarshalReleaseManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(t.TempDir(), "release")
	if err := writeReleaseFixtureBundle(bundle, manifest, encoded, ed25519.Sign(private, encoded)); err != nil {
		t.Fatal(err)
	}
	return plan, bundle, manifest, private, map[string]ed25519.PublicKey{plan.Authority.Installation.ReleaseTrustKeyID: public}
}

func rewriteInitialAdmissionEnvelope(t *testing.T, bundle string, manifest setup.ReleaseManifest, private ed25519.PrivateKey) {
	t.Helper()
	sealed, err := setup.SealReleaseManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := setup.MarshalReleaseManifest(sealed)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundle, setup.ReleaseManifestFilename), encoded, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundle, setup.ReleaseManifestSignatureFilename), ed25519.Sign(private, encoded), 0o644); err != nil {
		t.Fatal(err)
	}
}

func releaseAdmissionTreeSnapshot(t *testing.T, root string) string {
	t.Helper()
	var entries []string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		entries = append(entries, strings.TrimPrefix(path, root+"/")+":"+info.Mode().String()+":"+strconv.FormatInt(info.Size(), 10))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(entries)
	return strings.Join(entries, "\n")
}
