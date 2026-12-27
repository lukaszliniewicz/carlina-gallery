//go:build linux

package releasepack

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

func TestPackageCreatesDeterministicExactBundle(t *testing.T) {
	t.Parallel()
	fixture := newPackageFixture(t)
	first, err := Package(context.Background(), fixture.request)
	if err != nil {
		t.Fatalf("Package() error = %v", err)
	}
	if first.Revision != fixture.request.Spec.Revision || first.BundlePath != fixture.request.Output || first.FileCount != 9 || len(first.ManifestSHA256) != 64 {
		t.Fatalf("Package() result = %#v", first)
	}
	assertExactBundle(t, fixture.request.Output, fixture.keyID, fixture.public)

	secondRequest := fixture.request
	secondRequest.Output = filepath.Join(fixture.root, "bundle-two")
	second, err := Package(context.Background(), secondRequest)
	if err != nil {
		t.Fatalf("second Package() error = %v", err)
	}
	if first.ManifestSHA256 != second.ManifestSHA256 || !bytes.Equal(bundleDigests(t, first.BundlePath), bundleDigests(t, second.BundlePath)) {
		t.Fatalf("same inputs produced different packages: first=%#v second=%#v", first, second)
	}
}

func TestPackageStreamsLargeGalleryd(t *testing.T) {
	fixture := newPackageFixture(t)
	large := bytes.Repeat([]byte("galleryd-stream-data\n"), (1<<20)/20+128)
	if err := os.WriteFile(fixture.request.Sources.Galleryd, large, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Package(context.Background(), fixture.request); err != nil {
		t.Fatalf("Package() large galleryd error = %v", err)
	}
	info, err := os.Stat(filepath.Join(fixture.request.Output, "galleryd"))
	if err != nil || info.Size() <= 1<<20 {
		t.Fatalf("large galleryd was not packaged: size=%d err=%v", info.Size(), err)
	}
	assertExactBundle(t, fixture.request.Output, fixture.keyID, fixture.public)
}

func TestPackageRejectsSymlinkAncestorsAndSameSizeMutation(t *testing.T) {
	t.Run("source ancestor", func(t *testing.T) {
		fixture := newPackageFixture(t)
		realWeb := filepath.Join(fixture.root, "real-web")
		if err := os.Rename(fixture.web, realWeb); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(fixture.root, "linked-web")
		if err := os.Symlink(realWeb, link); err != nil {
			t.Fatal(err)
		}
		fixture.request.Sources.WebBuild = link
		if _, err := Package(context.Background(), fixture.request); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("symlinked source ancestor error = %v", err)
		}
	})
	t.Run("output ancestor", func(t *testing.T) {
		fixture := newPackageFixture(t)
		realParent := filepath.Join(fixture.root, "real-output")
		if err := os.Mkdir(realParent, 0o755); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(fixture.root, "linked-output")
		if err := os.Symlink(realParent, link); err != nil {
			t.Fatal(err)
		}
		fixture.request.Output = filepath.Join(link, "bundle")
		if _, err := Package(context.Background(), fixture.request); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("symlinked output ancestor error = %v", err)
		}
	})
	t.Run("same-size source mutation", func(t *testing.T) {
		fixture := newPackageFixture(t)
		parent, _, err := openAbsoluteDirectory(fixture.root)
		if err != nil {
			t.Fatal(err)
		}
		defer unix.Close(parent) //nolint:errcheck
		name, stage, identity, err := createStage(parent, "bundle")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = removeKnownStage(parent, name, identity) }()
		writer := &stageWriter{directories: []int{stage}}
		defer writer.close()
		original, err := os.ReadFile(fixture.request.Sources.Galleryd)
		if err != nil {
			t.Fatal(err)
		}
		writer.beforeSourceRecheck = func() {
			_ = os.WriteFile(fixture.request.Sources.Galleryd, bytes.Repeat([]byte("x"), len(original)), 0o644)
		}
		sourceFD, sourceIdentity, err := openInputFile(fixture.request.Sources.Galleryd)
		if err != nil {
			t.Fatal(err)
		}
		defer unix.Close(sourceFD) //nolint:errcheck
		if _, err := writer.copyFile(context.Background(), stage, "galleryd", executableFileMode, sourceFD, sourceIdentity); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("same-size mutation copy error = %v", err)
		}
	})
}

func TestPinnedOutputParentResistsPathSwap(t *testing.T) {
	root := t.TempDir()
	parentPath := filepath.Join(root, "output")
	victim := filepath.Join(root, "victim")
	if err := os.Mkdir(parentPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(victim, 0o755); err != nil {
		t.Fatal(err)
	}
	parent, _, err := openAbsoluteDirectory(parentPath)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(parent) //nolint:errcheck
	stageName, stage, _, err := createStage(parent, "bundle")
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Close(stage); err != nil {
		t.Fatal(err)
	}
	displaced := filepath.Join(root, "displaced")
	if err := os.Rename(parentPath, displaced); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, parentPath); err != nil {
		t.Fatal(err)
	}
	if err := unix.Renameat2(parent, stageName, parent, "bundle", unix.RENAME_NOREPLACE); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(displaced, "bundle")); err != nil {
		t.Fatalf("pinned parent did not receive bundle: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(victim, "bundle")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("path swap redirected output into victim: %v", err)
	}
}

func TestPackageRejectsInvalidSpecAndOutputConflict(t *testing.T) {
	t.Parallel()
	fixture := newPackageFixture(t)
	for _, test := range []struct {
		name   string
		adjust func(*Request)
	}{
		{name: "short revision", adjust: func(request *Request) { request.Spec.Revision = "abc" }},
		{name: "uppercase revision", adjust: func(request *Request) { request.Spec.Revision = strings.Repeat("A", 40) }},
		{name: "schema excludes latest", adjust: func(request *Request) { request.Spec.SchemaMax = 14 }},
		{name: "schema minimum exceeds maximum", adjust: func(request *Request) { request.Spec.SchemaMin, request.Spec.SchemaMax = 19, 18 }},
		{name: "unsafe key ID", adjust: func(request *Request) { request.Spec.KeyID = "bad key" }},
		{name: "unsafe version", adjust: func(request *Request) { request.Spec.Version = "build version" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := fixture.request
			test.adjust(&request)
			if _, err := Package(context.Background(), request); !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("Package() error = %v, want invalid input", err)
			}
		})
	}
	if err := os.Mkdir(fixture.request.Output, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Package(context.Background(), fixture.request); !errors.Is(err, ErrOutputExists) || !IsOutputConflict(err) {
		t.Fatalf("Package() conflict error = %v", err)
	}
}

func TestPackageResumesOnlyExactOutputAfterParentFsyncFailure(t *testing.T) {
	fixture := newPackageFixture(t)
	failParentSync := false
	operations := releasePackageOps{
		fsync: func(fd int) error {
			if failParentSync {
				failParentSync = false
				return unix.EIO
			}
			return unix.Fsync(fd)
		},
		beforePublishParentSync: func() { failParentSync = true },
	}
	if _, err := packageWithOps(context.Background(), fixture.request, operations); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("initial package error=%v, want post-rename fsync ambiguity", err)
	}
	if _, err := os.Lstat(fixture.request.Output); err != nil {
		t.Fatalf("renamed output disappeared after ambiguous fsync: %v", err)
	}
	parentFD, parentIdentity, err := openAbsoluteDirectory(filepath.Dir(fixture.request.Output))
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Close(parentFD); err != nil {
		t.Fatal(err)
	}
	parentResynced := false
	resumed, err := packageWithOps(context.Background(), fixture.request, releasePackageOps{fsync: func(fd int) error {
		identity, identityErr := identityForFD(fd)
		if identityErr == nil && parentIdentity.sameObject(identity) {
			parentResynced = true
		}
		return unix.Fsync(fd)
	}})
	if err != nil {
		t.Fatalf("exact retry did not resume: %v", err)
	}
	if resumed.BundlePath != fixture.request.Output || !parentResynced {
		t.Fatalf("resume result=%#v", resumed)
	}
	assertExactBundle(t, fixture.request.Output, fixture.keyID, fixture.public)

	changed := fixture.request
	if err := os.WriteFile(changed.Sources.WebBuild+"/index.html", []byte("not the resumed release\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Package(context.Background(), changed); !errors.Is(err, ErrOutputExists) {
		t.Fatalf("non-identical retry error=%v, want output conflict", err)
	}
}

func TestResultJSONAndHostileOutputPathsFailClosed(t *testing.T) {
	result := Result{Revision: strings.Repeat("a", 40), BundlePath: "/tmp/release", ManifestSHA256: strings.Repeat("b", 64), FileCount: 7}
	var decoded Result
	if err := json.Unmarshal([]byte(FormatResult(result)), &decoded); err != nil || decoded != result {
		t.Fatalf("FormatResult JSON=%q decoded=%#v err=%v", FormatResult(result), decoded, err)
	}
	if err := json.Unmarshal([]byte(FormatResult(Result{BundlePath: string([]byte{'/', 't', 'm', 'p', '/', 0xff})})), &decoded); err != nil {
		t.Fatalf("FormatResult invalid UTF-8 was not JSON: %v", err)
	}
	for _, suffix := range []string{"bundle\ncontrol", string([]byte{'b', 'u', 'n', 'd', 'l', 'e', 0xff})} {
		fixture := newPackageFixture(t)
		request := fixture.request
		request.Output = filepath.Join(fixture.root, suffix)
		if _, err := Package(context.Background(), request); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("Package() hostile output %q error=%v", suffix, err)
		}
	}
}

func TestPackageRejectsLinksSpecialFilesAndMalformedProtectedKeys(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		adjust func(*testing.T, packageFixture)
		want   error
	}{
		{
			name: "web symlink",
			adjust: func(t *testing.T, fixture packageFixture) {
				t.Helper()
				path := filepath.Join(fixture.web, "index.html")
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("outside", path); err != nil {
					t.Fatal(err)
				}
			},
			want: ErrInvalidInput,
		},
		{
			name: "web special file",
			adjust: func(t *testing.T, fixture packageFixture) {
				t.Helper()
				if err := unix.Mkfifo(filepath.Join(fixture.web, "pipe"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			want: ErrInvalidInput,
		},
		{
			name: "key wrong mode",
			adjust: func(t *testing.T, fixture packageFixture) {
				t.Helper()
				if err := os.Chmod(fixture.key, 0o644); err != nil {
					t.Fatal(err)
				}
			},
			want: ErrSigningKey,
		},
		{
			name: "key symlink",
			adjust: func(t *testing.T, fixture packageFixture) {
				t.Helper()
				if err := os.Remove(fixture.key); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("other-key", fixture.key); err != nil {
					t.Fatal(err)
				}
			},
			want: ErrSigningKey,
		},
		{
			name: "key malformed raw representation",
			adjust: func(t *testing.T, fixture packageFixture) {
				t.Helper()
				key, err := os.ReadFile(fixture.key)
				if err != nil {
					t.Fatal(err)
				}
				key[len(key)-1] ^= 1
				if err := os.WriteFile(fixture.key, key, os.FileMode(signingKeyMode)); err != nil {
					t.Fatal(err)
				}
			},
			want: ErrSigningKey,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newPackageFixture(t)
			test.adjust(t, fixture)
			_, err := Package(context.Background(), fixture.request)
			if !errors.Is(err, test.want) {
				t.Fatalf("Package() error = %v, want %v", err, test.want)
			}
			if strings.Contains(err.Error(), fixture.key) {
				t.Fatalf("key error leaked key path: %q", err)
			}
			matches, globErr := filepath.Glob(filepath.Join(fixture.root, ".bundle.staging-*"))
			if globErr != nil || len(matches) != 0 {
				t.Fatalf("failed package left staging directories: %v", matches)
			}
		})
	}
	if os.Geteuid() == 0 {
		t.Run("key wrong owner", func(t *testing.T) {
			fixture := newPackageFixture(t)
			if err := os.Chown(fixture.key, 1, 0); err != nil {
				t.Fatal(err)
			}
			if _, err := Package(context.Background(), fixture.request); !errors.Is(err, ErrSigningKey) {
				t.Fatalf("Package() error = %v, want signing-key failure", err)
			}
		})
	}
}

func TestVerifyBundleRejectsUnexpectedAndChangedPayload(t *testing.T) {
	t.Parallel()
	fixture := newPackageFixture(t)
	if _, err := Package(context.Background(), fixture.request); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.request.Output, "unexpected"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := VerifyBundle(fixture.request.Output, fixture.keyID, fixture.public); !errors.Is(err, ErrVerification) {
		t.Fatalf("VerifyBundle() extra error = %v", err)
	}
	if err := os.Remove(filepath.Join(fixture.request.Output, "unexpected")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.request.Output, "web", "index.html"), []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := VerifyBundle(fixture.request.Output, fixture.keyID, fixture.public); !errors.Is(err, ErrVerification) {
		t.Fatalf("VerifyBundle() changed error = %v", err)
	}
}

func TestValidateSpecAndBuildTimeString(t *testing.T) {
	t.Parallel()
	buildTime := time.Date(2026, 8, 12, 6, 27, 5, 0, time.UTC)
	spec := Spec{Version: "v1.2.3-rc.1+build.9", Revision: strings.Repeat("a", 40), BuildTime: buildTime, SchemaMin: 17, SchemaMax: packageFixtureSchema(t), KeyID: "release-2026"}
	if err := ValidateSpec(spec, 17); err != nil {
		t.Fatalf("ValidateSpec() error = %v", err)
	}
	if value, err := BuildTimeString(buildTime); err != nil || value != "2026-08-12T06:27:05Z" {
		t.Fatalf("BuildTimeString() = %q, %v", value, err)
	}
	if err := ValidateSpec(spec, spec.SchemaMax+1); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("ValidateSpec() beyond declared schema ceiling = %v, want ErrInvalidInput", err)
	}
}

type packageFixture struct {
	root    string
	web     string
	key     string
	keyID   string
	public  ed25519.PublicKey
	request Request
}

func packageFixtureSchema(t *testing.T) uint32 {
	t.Helper()
	latest, err := LatestSchemaVersion()
	if err != nil || latest == 0 {
		t.Fatalf("LatestSchemaVersion() = %d, %v", latest, err)
	}
	return latest
}

func newPackageFixture(t *testing.T) packageFixture {
	t.Helper()
	root := t.TempDir()
	web := filepath.Join(root, "web-build")
	scripts := filepath.Join(root, "scripts")
	if err := os.MkdirAll(filepath.Join(web, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(scripts, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFixtureFile(t, filepath.Join(root, "galleryd-input"), 0o644, []byte("galleryd release binary\n"))
	writeFixtureFile(t, filepath.Join(root, "third-party-notices-input"), 0o600, []byte("MapLibre style validator license notice\n"))
	writeFixtureFile(t, filepath.Join(web, "index.html"), 0o600, []byte("<!doctype html>\n"))
	writeFixtureFile(t, filepath.Join(web, "assets", "app.js"), 0o600, []byte("console.log('release')\n"))
	for _, script := range requiredScripts {
		writeFixtureFile(t, filepath.Join(scripts, script.name), 0o600, []byte("release input "+script.name+"\n"))
	}
	private := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, ed25519.SeedSize))
	key := filepath.Join(root, "release-private.key")
	writeFixtureFile(t, key, os.FileMode(signingKeyMode), private)
	public := append(ed25519.PublicKey(nil), private.Public().(ed25519.PublicKey)...)
	return packageFixture{
		root: root, web: web, key: key, keyID: "release-test",
		public: public,
		request: Request{
			Spec: Spec{Version: "v1.2.3", Revision: strings.Repeat("a", 40), BuildTime: time.Date(2026, 8, 12, 6, 27, 5, 0, time.UTC), SchemaMin: 17, SchemaMax: packageFixtureSchema(t), KeyID: "release-test"},
			Sources: Sources{
				Galleryd:         filepath.Join(root, "galleryd-input"),
				WebBuild:         web,
				ScriptsDir:       scripts,
				ThirdPartyNotice: filepath.Join(root, "third-party-notices-input"),
				KeyFile:          key,
			},
			Output: filepath.Join(root, "bundle"),
		},
	}
}

func writeFixtureFile(t *testing.T, path string, mode os.FileMode, contents []byte) {
	t.Helper()
	if err := os.WriteFile(path, contents, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func assertExactBundle(t *testing.T, root, keyID string, public ed25519.PublicKey) {
	t.Helper()
	if err := VerifyBundle(root, keyID, public); err != nil {
		t.Fatalf("VerifyBundle() error = %v", err)
	}
	manifestBytes, err := os.ReadFile(filepath.Join(root, setup.ReleaseManifestFilename))
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := setup.ParseReleaseManifest(manifestBytes)
	if err != nil {
		t.Fatal(err)
	}
	paths := make([]string, 0, len(manifest.Files))
	for _, entry := range manifest.Files {
		paths = append(paths, entry.Path)
		if entry.Mode != 0o644 && entry.Mode != 0o755 {
			t.Fatalf("unexpected mode in manifest: %#v", entry)
		}
	}
	want := []string{"THIRD_PARTY_NOTICES.txt", "galleryd", "scripts/build-media-stack.sh", "scripts/carlina-vips", "scripts/carlina-vipsheader", "scripts/libraw-capabilities.cpp", "scripts/vipsheader-fields.c", "web/assets/app.js", "web/index.html"}
	if !sort.StringsAreSorted(paths) || strings.Join(paths, ",") != strings.Join(want, ",") {
		t.Fatalf("manifest paths = %v, want %v", paths, want)
	}
	for _, relative := range []string{"galleryd", "scripts/build-media-stack.sh", "scripts/carlina-vips", "scripts/carlina-vipsheader"} {
		info, err := os.Stat(filepath.Join(root, relative))
		if err != nil || uint32(info.Mode().Perm()) != executableFileMode {
			t.Fatalf("%s mode = %v, %v", relative, info.Mode(), err)
		}
	}
	notice, err := os.ReadFile(filepath.Join(root, "THIRD_PARTY_NOTICES.txt"))
	if err != nil || string(notice) != "MapLibre style validator license notice\n" {
		t.Fatalf("third-party notices = %q, %v", notice, err)
	}
}

func bundleDigests(t *testing.T, root string) []byte {
	t.Helper()
	items := make([]string, 0)
	if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		contents, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		hash := sha256.Sum256(contents)
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		items = append(items, filepath.ToSlash(relative)+":"+string(hash[:]))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	sort.Strings(items)
	return []byte(strings.Join(items, "\n"))
}
