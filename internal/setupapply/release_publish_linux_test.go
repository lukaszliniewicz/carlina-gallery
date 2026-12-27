//go:build linux

package setupapply

import (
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
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimecontract"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

const (
	releaseGallerydPath = "galleryd"
	releaseWebIndexPath = "web/index.html"
)

func TestPublishSignedReleaseCreatesAndResumesExactCandidate(t *testing.T) {
	plan, config, bundle, manifest, signature := newReleasePublisherFixture(t)
	if err := os.MkdirAll(filepath.Dir(plan.Authority.Installation.CurrentReleaseLink), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/unrelated-current", plan.Authority.Installation.CurrentReleaseLink); err != nil {
		t.Fatal(err)
	}
	if err := validateInstalledPublishAuthority(plan, config); err != nil {
		expected, _ := setup.MarshalInstallationDocument(plan.Authority.Installation)
		actual, readErr := os.ReadFile(config.installation)
		t.Fatalf("fixture authority validation: %v (read %v expected=%q actual=%q)", err, readErr, expected, actual)
	}
	source, err := openPublishSourceRoot(bundle)
	if err != nil {
		t.Fatalf("fixture source: %v", err)
	}
	defer unix.Close(source.fd)
	manifestBytes, sourceSignature, sourceManifest, err := readPublishEnvelope(context.Background(), source)
	if err != nil {
		t.Fatalf("fixture envelope: %v", err)
	}
	if err := validatePublishSourceTree(context.Background(), source, sourceManifest, manifestBytes, sourceSignature); err != nil {
		t.Fatalf("fixture source tree: %v", err)
	}
	result, err := publishSignedReleaseWithConfig(context.Background(), plan, bundle, testReleaseOperationID, config)
	if err != nil {
		t.Fatalf("first publish: %v", err)
	}
	if result != (ReleasePublishResult{State: ReleasePublishStatusCreated, Tree: ReleasePublishStatusCreated}) {
		t.Fatalf("first result = %#v", result)
	}
	assertReleasePublisherTree(t, filepath.Join(plan.Authority.Installation.ReleaseRoot, manifest.Revision), manifest, signature)
	if target, err := os.Readlink(plan.Authority.Installation.CurrentReleaseLink); err != nil || target != "/unrelated-current" {
		t.Fatalf("publisher changed current link: target=%q err=%v", target, err)
	}

	result, err = publishSignedReleaseWithConfig(context.Background(), plan, bundle, testReleaseOperationID, config)
	if err != nil {
		t.Fatalf("resume publish: %v", err)
	}
	if result != (ReleasePublishResult{State: ReleasePublishStatusUnchanged, Tree: ReleasePublishStatusUnchanged}) {
		t.Fatalf("resume result = %#v", result)
	}
	stateBytes, err := os.ReadFile(plan.Authority.Installation.ReleaseStateFile)
	if err != nil {
		t.Fatal(err)
	}
	state, err := setup.ParseReleaseState(stateBytes)
	if err != nil || state.Candidate == nil || state.Candidate.Phase != setup.CandidatePhasePrepared {
		t.Fatalf("state after publish = %#v, %v", state, err)
	}
}

func TestPublishSignedReleaseRejectsBundleBeforeStateMutation(t *testing.T) {
	plan, config, bundle, manifest, _ := newReleasePublisherFixture(t)
	signaturePath := filepath.Join(bundle, setup.ReleaseManifestSignatureFilename)
	if err := os.WriteFile(signaturePath, make([]byte, ed25519.SignatureSize), 0o644); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(plan.Authority.Installation.ReleaseStateFile)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishSignedReleaseWithConfig(context.Background(), plan, bundle, testReleaseOperationID, config); !errors.Is(err, ErrConflict) {
		t.Fatalf("bad signature error = %v", err)
	}
	after, err := os.ReadFile(plan.Authority.Installation.ReleaseStateFile)
	if err != nil || string(after) != string(before) {
		t.Fatalf("bad signature mutated state: %v", err)
	}
	if _, err := os.Stat(filepath.Join(plan.Authority.Installation.ReleaseRoot, manifest.Revision)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bad signature published a tree: %v", err)
	}
}

func TestPublishSignedReleaseRejectsExtraAndLinkedSourceEntries(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(t *testing.T, bundle string)
	}{
		{name: "extra", mutate: func(t *testing.T, bundle string) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(bundle, "unexpected"), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "symlink", mutate: func(t *testing.T, bundle string) {
			t.Helper()
			if err := os.Symlink(releaseGallerydPath, filepath.Join(bundle, "linked")); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "fifo", mutate: func(t *testing.T, bundle string) {
			t.Helper()
			if err := unix.Mkfifo(filepath.Join(bundle, "pipe"), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "wrong mode", mutate: func(t *testing.T, bundle string) {
			t.Helper()
			if err := os.Chmod(filepath.Join(bundle, releaseGallerydPath), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan, config, bundle, _, _ := newReleasePublisherFixture(t)
			test.mutate(t, bundle)
			if _, err := publishSignedReleaseWithConfig(context.Background(), plan, bundle, testReleaseOperationID, config); !errors.Is(err, ErrConflict) {
				t.Fatalf("publish error = %v", err)
			}
		})
	}
}

func TestPublishSignedReleaseCASFailureLeavesResumableState(t *testing.T) {
	plan, config, bundle, manifest, _ := newReleasePublisherFixture(t)
	config.renameReplace = func(int, string, int, string) error { return unix.EIO }
	if _, err := publishSignedReleaseWithConfig(context.Background(), plan, bundle, testReleaseOperationID, config); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("CAS failure error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(plan.Authority.Installation.ReleaseRoot, manifest.Revision)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("CAS failure published tree: %v", err)
	}
	config.renameReplace = unix.Renameat
	result, err := publishSignedReleaseWithConfig(context.Background(), plan, bundle, testReleaseOperationID, config)
	if err != nil || result != (ReleasePublishResult{State: ReleasePublishStatusCreated, Tree: ReleasePublishStatusCreated}) {
		t.Fatalf("resume result=%#v err=%v", result, err)
	}
}

func TestPublishSignedReleasePreflightsExistingTargetBeforeStateMutation(t *testing.T) {
	plan, config, bundle, manifest, _ := newReleasePublisherFixture(t)
	if err := convergePublishReleaseLayout(context.Background(), plan.Authority.Installation.ReleaseRoot, config); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(plan.Authority.Installation.ReleaseRoot, manifest.Revision)
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(plan.Authority.Installation.ReleaseStateFile)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishSignedReleaseWithConfig(context.Background(), plan, bundle, testReleaseOperationID, config); !errors.Is(err, ErrConflict) {
		t.Fatalf("mismatched target error = %v", err)
	}
	after, err := os.ReadFile(plan.Authority.Installation.ReleaseStateFile)
	if err != nil || string(after) != string(before) {
		t.Fatalf("mismatched target mutated state: %v", err)
	}
}

func TestPublishSignedReleaseRootAndCancellationGatesDoNotMutate(t *testing.T) {
	for _, test := range []struct {
		name   string
		adjust func(*releasePublisherConfig) context.Context
		want   error
	}{
		{name: "root", adjust: func(config *releasePublisherConfig) context.Context {
			config.requireRoot = true
			config.isRoot = func() bool { return false }
			return context.Background()
		}, want: ErrUnavailable},
		{name: "cancelled", adjust: func(_ *releasePublisherConfig) context.Context {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return ctx
		}, want: ErrUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan, config, bundle, manifest, _ := newReleasePublisherFixture(t)
			before, err := os.ReadFile(plan.Authority.Installation.ReleaseStateFile)
			if err != nil {
				t.Fatal(err)
			}
			ctx := test.adjust(&config)
			if _, err := publishSignedReleaseWithConfig(ctx, plan, bundle, testReleaseOperationID, config); !errors.Is(err, test.want) {
				t.Fatalf("gate error = %v", err)
			}
			after, err := os.ReadFile(plan.Authority.Installation.ReleaseStateFile)
			if err != nil || string(after) != string(before) {
				t.Fatalf("gate mutated state: %v", err)
			}
			if _, err := os.Stat(filepath.Join(plan.Authority.Installation.ReleaseRoot, manifest.Revision)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("gate published tree: %v", err)
			}
		})
	}
}

func TestConvergePublishReleaseLayoutCreatesAndRejectsTampering(t *testing.T) {
	t.Run("create and rerun", func(t *testing.T) {
		plan, config, _, _, _ := newReleasePublisherFixture(t)
		container := filepath.Dir(plan.Authority.Installation.ReleaseRoot)
		if _, err := os.Lstat(container); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("fixture precreated release container: %v", err)
		}
		if err := convergePublishReleaseLayout(context.Background(), plan.Authority.Installation.ReleaseRoot, config); err != nil {
			t.Fatal(err)
		}
		for _, directory := range []string{container, plan.Authority.Installation.ReleaseRoot} {
			info, err := os.Stat(directory)
			if err != nil || !info.IsDir() || info.Mode().Perm() != publishDirectoryMode {
				t.Fatalf("release layout %q = %#v, %v", directory, info, err)
			}
		}
		if err := convergePublishReleaseLayout(context.Background(), plan.Authority.Installation.ReleaseRoot, config); err != nil {
			t.Fatalf("exact rerun: %v", err)
		}
	})
	t.Run("mkdir EEXIST race does not adopt directory", func(t *testing.T) {
		plan, config, _, _, _ := newReleasePublisherFixture(t)
		container := filepath.Dir(plan.Authority.Installation.ReleaseRoot)
		original := config.mkdirDirectory
		config.mkdirDirectory = func(parent int, name string, mode uint32) error {
			if err := original(parent, name, mode); err != nil {
				return err
			}
			if err := unix.Fchmodat(parent, name, 0o700, 0); err != nil {
				t.Fatal(err)
			}
			return unix.EEXIST
		}
		if err := convergePublishReleaseLayout(context.Background(), plan.Authority.Installation.ReleaseRoot, config); !errors.Is(err, ErrConflict) {
			t.Fatalf("mkdir race error = %v", err)
		}
		info, err := os.Stat(container)
		if err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("mkdir race directory was adopted: %#v, %v", info, err)
		}
	})
	t.Run("parent fsync ambiguity resumes", func(t *testing.T) {
		plan, config, _, _, _ := newReleasePublisherFixture(t)
		container := filepath.Dir(plan.Authority.Installation.ReleaseRoot)
		original := config.syncDirectory
		failed := false
		config.syncDirectory = func(fd int) error {
			name, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
			if err == nil && name == filepath.Dir(container) && !failed {
				failed = true
				return unix.EIO
			}
			return original(fd)
		}
		if err := convergePublishReleaseLayout(context.Background(), plan.Authority.Installation.ReleaseRoot, config); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("ambiguous parent fsync error = %v", err)
		}
		if _, err := os.Stat(container); err != nil {
			t.Fatalf("container was not created before parent fsync ambiguity: %v", err)
		}
		retryContainerSyncs := 0
		retryParentSyncs := 0
		config.syncDirectory = func(fd int) error {
			name, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
			if err == nil {
				switch name {
				case container:
					retryContainerSyncs++
				case filepath.Dir(container):
					retryParentSyncs++
				}
			}
			return original(fd)
		}
		if err := convergePublishReleaseLayout(context.Background(), plan.Authority.Installation.ReleaseRoot, config); err != nil {
			t.Fatalf("exact rerun did not repair parent durability: %v", err)
		}
		// One container sync is its exact-existing retry; the other persists the
		// newly created release-root entry. The parent sync is the missing
		// durability edge this regression protects.
		if retryContainerSyncs < 2 || retryParentSyncs < 1 {
			t.Fatalf("retry fsyncs container=%d parent=%d, want at least 2 and 1", retryContainerSyncs, retryParentSyncs)
		}
	})
	for _, test := range []struct {
		name  string
		setup func(t *testing.T, container, releaseRoot string, config releasePublisherConfig)
	}{
		{name: "wrong mode", setup: func(t *testing.T, container, _ string, config releasePublisherConfig) {
			t.Helper()
			if err := os.Mkdir(container, publishDirectoryMode); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(container, 0o700); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "wrong owner", setup: func(t *testing.T, container, _ string, _ releasePublisherConfig) {
			t.Helper()
			if err := os.Mkdir(container, publishDirectoryMode); err != nil {
				t.Fatal(err)
			}
			if os.Geteuid() == 0 {
				if err := os.Chown(container, 1, 1); err != nil {
					t.Fatal(err)
				}
				return
			}
		}},
		{name: "symlink", setup: func(t *testing.T, container, _ string, _ releasePublisherConfig) {
			t.Helper()
			if err := os.Symlink("elsewhere", container); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "special", setup: func(t *testing.T, container, _ string, _ releasePublisherConfig) {
			t.Helper()
			if err := unix.Mkfifo(container, 0o644); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan, config, _, _, _ := newReleasePublisherFixture(t)
			container := filepath.Dir(plan.Authority.Installation.ReleaseRoot)
			test.setup(t, container, plan.Authority.Installation.ReleaseRoot, config)
			if test.name == "wrong owner" && os.Geteuid() != 0 {
				config.root.uid++
			}
			if err := convergePublishReleaseLayout(context.Background(), plan.Authority.Installation.ReleaseRoot, config); err == nil {
				t.Fatal("tampered release layout converged")
			}
		})
	}
}

func TestPublishSignedReleaseCleansFailedStageAndResumesCandidate(t *testing.T) {
	plan, config, bundle, manifest, _ := newReleasePublisherFixture(t)
	verify := config.verifyTree
	config.verifyTree = func(context.Context, string, []byte, []byte, setup.ReleaseManifest) bool { return false }
	if _, err := publishSignedReleaseWithConfig(context.Background(), plan, bundle, testReleaseOperationID, config); !errors.Is(err, ErrConflict) {
		t.Fatalf("tree failure error = %v", err)
	}
	assertNoPublishStages(t, plan.Authority.Installation.ReleaseRoot)
	if _, err := os.Stat(filepath.Join(plan.Authority.Installation.ReleaseRoot, manifest.Revision)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("tree failure published target: %v", err)
	}
	config.verifyTree = verify
	result, err := publishSignedReleaseWithConfig(context.Background(), plan, bundle, testReleaseOperationID, config)
	if err != nil || result != (ReleasePublishResult{State: ReleasePublishStatusUnchanged, Tree: ReleasePublishStatusCreated}) {
		t.Fatalf("candidate resume = %#v, %v", result, err)
	}
	assertNoPublishStages(t, plan.Authority.Installation.ReleaseRoot)
}

func TestPublishSignedReleaseRecoversOnlyKnownInterruptedStagesForOperation(t *testing.T) {
	plan, config, bundle, manifest, signature := newReleasePublisherFixture(t)
	complete := publishStagingPrefix(testReleaseOperationID) + "crashed-complete"
	writeInterruptedPublishStage(t, plan, manifest, signature, complete)
	partial := publishStagingPrefix(testReleaseOperationID) + "crashed-partial"
	if err := os.Mkdir(filepath.Join(plan.Authority.Installation.ReleaseRoot, partial), publishDirectoryMode); err != nil {
		t.Fatal(err)
	}

	result, err := publishSignedReleaseWithConfig(context.Background(), plan, bundle, testReleaseOperationID, config)
	if err != nil || result != (ReleasePublishResult{State: ReleasePublishStatusCreated, Tree: ReleasePublishStatusCreated}) {
		t.Fatalf("interrupted-stage recovery = %#v, %v", result, err)
	}
	assertNoPublishStages(t, plan.Authority.Installation.ReleaseRoot)
	assertCurrentLinkUntouched(t, plan)
}

func TestPublishSignedReleaseInterruptedStageRecoveryFailsClosedForUnknownOrOtherOperation(t *testing.T) {
	t.Run("same operation unknown", func(t *testing.T) {
		plan, config, bundle, manifest, signature := newReleasePublisherFixture(t)
		stage := publishStagingPrefix(testReleaseOperationID) + "unknown"
		writeInterruptedPublishStage(t, plan, manifest, signature, stage)
		if err := os.WriteFile(filepath.Join(plan.Authority.Installation.ReleaseRoot, stage, "unexpected"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := publishSignedReleaseWithConfig(context.Background(), plan, bundle, testReleaseOperationID, config); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("unknown interrupted stage error = %v", err)
		}
		if _, err := os.Lstat(filepath.Join(plan.Authority.Installation.ReleaseRoot, stage)); err != nil {
			t.Fatalf("unknown stage was removed: %v", err)
		}
		assertCurrentLinkUntouched(t, plan)
	})
	t.Run("other operation untouched", func(t *testing.T) {
		plan, config, bundle, _, _ := newReleasePublisherFixture(t)
		if err := convergePublishReleaseLayout(context.Background(), plan.Authority.Installation.ReleaseRoot, config); err != nil {
			t.Fatal(err)
		}
		otherOperation := "22222222-2222-4222-8222-222222222222"
		foreignStage := publishStagingPrefix(otherOperation) + "crashed"
		if err := os.Mkdir(filepath.Join(plan.Authority.Installation.ReleaseRoot, foreignStage), publishDirectoryMode); err != nil {
			t.Fatal(err)
		}
		if _, err := publishSignedReleaseWithConfig(context.Background(), plan, bundle, testReleaseOperationID, config); err != nil {
			t.Fatalf("publish with foreign stage: %v", err)
		}
		if _, err := os.Lstat(filepath.Join(plan.Authority.Installation.ReleaseRoot, foreignStage)); err != nil {
			t.Fatalf("foreign stage was touched: %v", err)
		}
		assertCurrentLinkUntouched(t, plan)
	})
}

func TestPublishSignedReleaseCleansStageAfterPopulateRevalidationAndCancellationFailure(t *testing.T) {
	for _, test := range []struct {
		name   string
		adjust func(*releasePublisherConfig, string, context.CancelFunc)
		want   error
	}{
		{name: "populate", adjust: func(config *releasePublisherConfig, _ string, _ context.CancelFunc) {
			original := config.syncFile
			calls := 0
			config.syncFile = func(fd int) error {
				calls++
				if calls == 2 { // State durability succeeded; the first stage sidecar did not.
					return unix.EIO
				}
				return original(fd)
			}
		}, want: ErrUnavailable},
		{name: "source revalidation", adjust: func(config *releasePublisherConfig, bundle string, _ context.CancelFunc) {
			original := config.syncDirectory
			config.syncDirectory = func(fd int) error {
				err := original(fd)
				if err != nil {
					return err
				}
				stage, readErr := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
				if readErr != nil || !strings.Contains(filepath.Base(stage), ".carlina-release-") {
					return nil
				}
				if _, statErr := os.Stat(filepath.Join(stage, releaseWebIndexPath)); statErr == nil {
					if _, statErr := os.Stat(filepath.Join(bundle, "unexpected")); errors.Is(statErr, os.ErrNotExist) {
						return os.WriteFile(filepath.Join(bundle, "unexpected"), []byte("x"), 0o644)
					}
				}
				return nil
			}
		}, want: ErrConflict},
		{name: "cancellation", adjust: func(config *releasePublisherConfig, _ string, cancel context.CancelFunc) {
			original := config.syncDirectory
			config.syncDirectory = func(fd int) error {
				err := original(fd)
				if err != nil {
					return err
				}
				stage, readErr := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
				if readErr == nil && strings.Contains(filepath.Base(stage), ".carlina-release-") {
					if _, manifestErr := os.Stat(filepath.Join(stage, setup.ReleaseManifestFilename)); manifestErr == nil {
						if _, signatureErr := os.Stat(filepath.Join(stage, setup.ReleaseManifestSignatureFilename)); errors.Is(signatureErr, os.ErrNotExist) {
							cancel()
						}
					}
				}
				return nil
			}
		}, want: ErrConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan, config, bundle, manifest, _ := newReleasePublisherFixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			test.adjust(&config, bundle, cancel)
			if _, err := publishSignedReleaseWithConfig(ctx, plan, bundle, testReleaseOperationID, config); !errors.Is(err, test.want) {
				t.Fatalf("publish error = %v, want %v", err, test.want)
			}
			assertNoPublishStages(t, plan.Authority.Installation.ReleaseRoot)
			if _, err := os.Stat(filepath.Join(plan.Authority.Installation.ReleaseRoot, manifest.Revision)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("failure published target: %v", err)
			}
			assertCurrentLinkUntouched(t, plan)
		})
	}
}

func TestPublishSignedReleaseReportsUnavailableWhenStageCleanupFindsUnknownNode(t *testing.T) {
	plan, config, bundle, _, _ := newReleasePublisherFixture(t)
	config.verifyTree = func(_ context.Context, root string, _ []byte, _ []byte, _ setup.ReleaseManifest) bool {
		if err := os.WriteFile(filepath.Join(root, "unexpected"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		return false
	}
	if _, err := publishSignedReleaseWithConfig(context.Background(), plan, bundle, testReleaseOperationID, config); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("cleanup failure error = %v", err)
	}
	entries, err := os.ReadDir(plan.Authority.Installation.ReleaseRoot)
	if err != nil || len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), ".carlina-release-") {
		t.Fatalf("unexpected retained stage entries = %#v, %v", entries, err)
	}
	assertCurrentLinkUntouched(t, plan)
}

func TestPublishSignedReleaseCurrentAndPreviousReuse(t *testing.T) {
	t.Run("current exact", func(t *testing.T) {
		plan, config, bundle, manifest, _ := newReleasePublisherFixture(t)
		publishFixtureRelease(t, plan, config, bundle, testReleaseOperationID)
		digest := mustPublishDigest(t, manifest)
		writePublishState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 2, Current: &setup.ReleaseRecord{
			Revision: manifest.Revision, ManifestSHA256: digest, SchemaMin: manifest.SchemaMin, SchemaMax: manifest.SchemaMax,
			AcceptedAt: time.Date(2026, 8, 11, 13, 0, 0, 0, time.UTC), OperationID: testReleaseOperationID,
		}})
		result, err := publishSignedReleaseWithConfig(context.Background(), plan, bundle, "22222222-2222-4222-8222-222222222222", config)
		if err != nil || result != (ReleasePublishResult{State: ReleasePublishStatusUnchanged, Tree: ReleasePublishStatusUnchanged}) {
			t.Fatalf("current reuse = %#v, %v", result, err)
		}
		assertCurrentLinkUntouched(t, plan)
	})
	t.Run("previous rollback", func(t *testing.T) {
		plan, config, bundle, manifest, _ := newReleasePublisherFixture(t)
		publishFixtureRelease(t, plan, config, bundle, testReleaseOperationID)
		digest := mustPublishDigest(t, manifest)
		writePublishState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 2,
			Previous: &setup.ReleaseRecord{Revision: manifest.Revision, ManifestSHA256: digest, SchemaMin: manifest.SchemaMin, SchemaMax: manifest.SchemaMax,
				AcceptedAt: time.Date(2026, 8, 11, 10, 0, 0, 0, time.UTC), OperationID: testReleaseOperationID},
			Current: &setup.ReleaseRecord{Revision: strings.Repeat("b", 40), ManifestSHA256: strings.Repeat("b", 64), SchemaMin: 1, SchemaMax: 1,
				AcceptedAt: time.Date(2026, 8, 11, 11, 0, 0, 0, time.UTC), OperationID: "33333333-3333-4333-8333-333333333333"},
		})
		operation := "22222222-2222-4222-8222-222222222222"
		result, err := publishSignedReleaseWithConfig(context.Background(), plan, bundle, operation, config)
		if err != nil || result != (ReleasePublishResult{State: ReleasePublishStatusCreated, Tree: ReleasePublishStatusUnchanged}) {
			t.Fatalf("previous reuse = %#v, %v", result, err)
		}
		contents, err := os.ReadFile(plan.Authority.Installation.ReleaseStateFile)
		if err != nil {
			t.Fatal(err)
		}
		state, err := setup.ParseReleaseState(contents)
		if err != nil || state.Candidate == nil || state.Candidate.OperationID != operation || state.Candidate.Revision != manifest.Revision {
			t.Fatalf("rollback candidate = %#v, %v", state.Candidate, err)
		}
		assertCurrentLinkUntouched(t, plan)
	})
}

func TestPublishSignedReleaseRejectsTrustAndMissingPayloadBeforeState(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*releasePublisherConfig, string)
	}{
		{name: "unknown key", mutate: func(config *releasePublisherConfig, _ string) { config.trustKeys = nil }},
		{name: "wrong key", mutate: func(config *releasePublisherConfig, _ string) {
			config.trustKeys = map[string]ed25519.PublicKey{"other": make(ed25519.PublicKey, ed25519.PublicKeySize)}
		}},
		{name: "missing payload", mutate: func(_ *releasePublisherConfig, bundle string) {
			_ = os.Remove(filepath.Join(bundle, releaseGallerydPath))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan, config, bundle, _, _ := newReleasePublisherFixture(t)
			before, err := os.ReadFile(plan.Authority.Installation.ReleaseStateFile)
			if err != nil {
				t.Fatal(err)
			}
			test.mutate(&config, bundle)
			if _, err := publishSignedReleaseWithConfig(context.Background(), plan, bundle, testReleaseOperationID, config); !errors.Is(err, ErrConflict) {
				t.Fatalf("publish error = %v", err)
			}
			after, err := os.ReadFile(plan.Authority.Installation.ReleaseStateFile)
			if err != nil || string(after) != string(before) {
				t.Fatalf("preflight mutation: %v", err)
			}
			assertCurrentLinkUntouched(t, plan)
		})
	}
}

func TestPublishSignedReleaseRejectsStateCASRace(t *testing.T) {
	plan, config, bundle, manifest, _ := newReleasePublisherFixture(t)
	statePath := plan.Authority.Installation.ReleaseStateFile
	originalSync := config.syncFile
	raced := false
	config.syncFile = func(fd int) error {
		if !raced {
			raced = true
			racedState, sealErr := setup.SealReleaseState(setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 1, Candidate: &setup.CandidateRelease{
				Revision: strings.Repeat("c", 40), ManifestSHA256: strings.Repeat("c", 64), SchemaMin: 1, SchemaMax: 1,
				PreparedAt: time.Date(2026, 8, 11, 12, 0, 0, 0, time.UTC), OperationID: "44444444-4444-4444-8444-444444444444", Phase: setup.CandidatePhasePrepared,
			}})
			if sealErr != nil {
				return sealErr
			}
			racedBytes, marshalErr := setup.MarshalReleaseState(racedState)
			if marshalErr != nil {
				return marshalErr
			}
			if err := os.WriteFile(statePath, racedBytes, publishStateMode); err != nil {
				return err
			}
		}
		return originalSync(fd)
	}
	if _, err := publishSignedReleaseWithConfig(context.Background(), plan, bundle, testReleaseOperationID, config); !errors.Is(err, ErrConflict) {
		t.Fatalf("CAS race error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(plan.Authority.Installation.ReleaseRoot, manifest.Revision)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("CAS race published tree: %v", err)
	}
	assertCurrentLinkUntouched(t, plan)
}

func TestPublishSignedReleaseResumesAfterStateAndTreeSyncAmbiguity(t *testing.T) {
	for _, test := range []struct {
		name   string
		adjust func(*releasePublisherConfig, *bool)
		want   ReleasePublishResult
	}{
		{name: "state", adjust: func(config *releasePublisherConfig, renamed *bool) {
			originalRename := config.renameReplace
			config.renameReplace = func(oldDirectory int, oldName string, newDirectory int, newName string) error {
				err := originalRename(oldDirectory, oldName, newDirectory, newName)
				if err == nil {
					*renamed = true
				}
				return err
			}
		}, want: ReleasePublishResult{State: ReleasePublishStatusUnchanged, Tree: ReleasePublishStatusCreated}},
		{name: "tree", adjust: func(config *releasePublisherConfig, renamed *bool) {
			originalRename := config.renameNoReplace
			config.renameNoReplace = func(oldDirectory int, oldName string, newDirectory int, newName string) error {
				err := originalRename(oldDirectory, oldName, newDirectory, newName)
				if err == nil {
					*renamed = true
				}
				return err
			}
		}, want: ReleasePublishResult{State: ReleasePublishStatusUnchanged, Tree: ReleasePublishStatusUnchanged}},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan, config, bundle, _, _ := newReleasePublisherFixture(t)
			originalSync := config.syncDirectory
			renamed := false
			test.adjust(&config, &renamed)
			config.syncDirectory = func(fd int) error {
				if renamed {
					return unix.EIO
				}
				return originalSync(fd)
			}
			if _, err := publishSignedReleaseWithConfig(context.Background(), plan, bundle, testReleaseOperationID, config); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("sync ambiguity error = %v", err)
			}
			config.syncDirectory = originalSync
			result, err := publishSignedReleaseWithConfig(context.Background(), plan, bundle, testReleaseOperationID, config)
			if err != nil || result != test.want {
				t.Fatalf("sync ambiguity resume = %#v, %v", result, err)
			}
			assertCurrentLinkUntouched(t, plan)
		})
	}
}

func TestPublishSignedReleaseExactRaceWinnerCleansStageAndSyncsParent(t *testing.T) {
	plan, config, bundle, manifest, _ := newReleasePublisherFixture(t)
	originalSync := config.syncDirectory
	winner := false
	config.renameNoReplace = func(oldDirectory int, oldName string, newDirectory int, newName string) error {
		if err := unix.Renameat(oldDirectory, oldName, newDirectory, newName); err != nil {
			return err
		}
		if err := unix.Mkdirat(oldDirectory, oldName, publishDirectoryMode); err != nil {
			return err
		}
		winner = true
		return unix.EEXIST
	}
	postCleanupSyncs := 0
	config.syncDirectory = func(fd int) error {
		if winner {
			postCleanupSyncs++
			if postCleanupSyncs == 2 { // Cleanup synced the parent; this is the required post-cleanup sync.
				return unix.EIO
			}
		}
		return originalSync(fd)
	}
	if _, err := publishSignedReleaseWithConfig(context.Background(), plan, bundle, testReleaseOperationID, config); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("race-winner sync error = %v", err)
	}
	assertNoPublishStages(t, plan.Authority.Installation.ReleaseRoot)
	if _, err := os.Stat(filepath.Join(plan.Authority.Installation.ReleaseRoot, manifest.Revision)); err != nil {
		t.Fatalf("race winner target missing: %v", err)
	}
	if postCleanupSyncs != 2 {
		t.Fatalf("post-cleanup parent syncs = %d, want 2", postCleanupSyncs)
	}
	config.syncDirectory = originalSync
	result, err := publishSignedReleaseWithConfig(context.Background(), plan, bundle, testReleaseOperationID, config)
	if err != nil || result != (ReleasePublishResult{State: ReleasePublishStatusUnchanged, Tree: ReleasePublishStatusUnchanged}) {
		t.Fatalf("race-winner resume = %#v, %v", result, err)
	}
	assertCurrentLinkUntouched(t, plan)
}

func publishFixtureRelease(t *testing.T, plan InitialPlan, config releasePublisherConfig, bundle, operation string) {
	t.Helper()
	if _, err := publishSignedReleaseWithConfig(context.Background(), plan, bundle, operation, config); err != nil {
		t.Fatalf("fixture publication: %v", err)
	}
}

func mustPublishDigest(t *testing.T, manifest setup.ReleaseManifest) string {
	t.Helper()
	digest, err := setup.ReleaseManifestDigest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	return digest
}

func writePublishState(t *testing.T, plan InitialPlan, state setup.ReleaseState) {
	t.Helper()
	sealed, err := setup.SealReleaseState(state)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := setup.MarshalReleaseState(sealed)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plan.Authority.Installation.ReleaseStateFile, encoded, publishStateMode); err != nil {
		t.Fatal(err)
	}
}

func assertCurrentLinkUntouched(t *testing.T, plan InitialPlan) {
	t.Helper()
	if _, err := os.Lstat(plan.Authority.Installation.CurrentReleaseLink); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("publisher changed current link: %v", err)
	}
}

func assertNoPublishStages(t *testing.T, releaseRoot string) {
	t.Helper()
	entries, err := os.ReadDir(releaseRoot)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".carlina-release-") {
			t.Fatalf("orphaned stage %q", entry.Name())
		}
	}
}

func writeInterruptedPublishStage(t *testing.T, plan InitialPlan, manifest setup.ReleaseManifest, signature []byte, stage string) {
	t.Helper()
	encoded, err := setup.MarshalReleaseManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeReleaseFixtureBundle(filepath.Join(plan.Authority.Installation.ReleaseRoot, stage), manifest, encoded, signature); err != nil {
		t.Fatal(err)
	}
}

const testReleaseOperationID = "11111111-1111-4111-8111-111111111111"

func TestPublishStagingPrefixUsesFullOperationHash(t *testing.T) {
	sum := sha256.Sum256([]byte(testReleaseOperationID))
	want := ".carlina-release-" + hex.EncodeToString(sum[:]) + "-"
	if got := publishStagingPrefix(testReleaseOperationID); got != want {
		t.Fatalf("publishStagingPrefix() = %q, want %q", got, want)
	}
}

func newReleasePublisherFixture(t *testing.T) (InitialPlan, releasePublisherConfig, string, setup.ReleaseManifest, []byte) {
	t.Helper()
	anchor := t.TempDir()
	input, applyConfig := testInputAndConfigAt(t, anchor)
	document := input.Installation
	document.ReleaseRoot = filepath.Join(anchor, "opt", "carlina-gallery", "releases")
	document.EnvironmentFile = filepath.Join(anchor, "etc", "carlina-gallery", runtimeEnvironmentName)
	document.UnitDirectory = filepath.Join(anchor, "etc", "systemd", "system")
	document.CurrentReleaseLink = filepath.Join(anchor, "opt", "carlina-gallery", "current")
	document.MediaStackRoot = filepath.Join(anchor, "opt", "carlina-media-stack")
	sealed, err := setup.SealInstallationDocument(document)
	if err != nil {
		t.Fatal(err)
	}
	input.Installation = sealed
	if _, err := applyWithConfig(context.Background(), input, applyConfig); err != nil {
		t.Fatalf("initial authority: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(filepath.Dir(document.ReleaseRoot)), publishDirectoryMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(filepath.Dir(document.ReleaseRoot)), publishDirectoryMode); err != nil {
		t.Fatal(err)
	}
	plan := InitialPlan{Authority: input}
	entries := releaseFixtureEntries()
	sort.Slice(entries, func(first, second int) bool { return entries[first].Path < entries[second].Path })
	manifest, err := setup.SealReleaseManifest(setup.ReleaseManifest{Version: setup.ReleaseManifestVersion, KeyID: document.ReleaseTrustKeyID,
		Revision: strings.Repeat("a", 40), SchemaMin: 1, SchemaMax: 1, MediaStackIdentity: runtimecontract.MediaStackIdentity, RuntimeContract: setup.ReleaseRuntimeContractV5, Files: entries})
	if err != nil {
		t.Fatal(err)
	}
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	manifestBytes, err := setup.MarshalReleaseManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	signature := ed25519.Sign(private, manifestBytes)
	bundle := filepath.Join(anchor, "bundle")
	if err := writeReleaseFixtureBundle(bundle, manifest, manifestBytes, signature); err != nil {
		t.Fatal(err)
	}
	serial := 0
	config := releasePublisherConfig{
		isRoot:       func() bool { return true },
		anchor:       anchor,
		root:         applyConfig.owner,
		installation: applyConfig.installationPath,
		lockPath:     applyConfig.lockPath,
		trustKeys:    map[string]ed25519.PublicKey{document.ReleaseTrustKeyID: public},
		now:          func() time.Time { return time.Date(2026, 8, 11, 12, 0, 0, 0, time.UTC) },
		acquireLock: func(ctx context.Context) (*os.File, error) {
			return acquireLock(ctx, applyConfig)
		},
		syncFile:        unix.Fsync,
		syncDirectory:   unix.Fsync,
		mkdirDirectory:  unix.Mkdirat,
		renameNoReplace: renameNoReplace,
		renameReplace:   unix.Renameat,
		stagingName: func(operation string) (string, error) {
			serial++
			return publishStagingPrefix(operation) + strconv.Itoa(serial), nil
		},
		verifyTree: func(_ context.Context, root string, manifestBytes, signature []byte, manifest setup.ReleaseManifest) bool {
			return releaseFixtureTreeValid(root, manifestBytes, signature, manifest)
		},
	}
	return plan, config, bundle, manifest, signature
}

func releaseFixtureDigest(contents []byte) string {
	sum := sha256.Sum256(contents)
	return hex.EncodeToString(sum[:])
}

func writeReleaseFixtureBundle(root string, manifest setup.ReleaseManifest, manifestBytes, signature []byte) error {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(root, setup.ReleaseManifestFilename), manifestBytes, 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(root, setup.ReleaseManifestSignatureFilename), signature, 0o644); err != nil {
		return err
	}
	for _, entry := range manifest.Files {
		contents, ok := releaseFixtureContents(entry.Path)
		if !ok || int64(len(contents)) != entry.Length || releaseFixtureDigest(contents) != entry.SHA256 {
			return errors.New("unknown release fixture payload")
		}
		path := filepath.Join(root, filepath.FromSlash(entry.Path))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, contents, os.FileMode(entry.Mode)); err != nil {
			return err
		}
	}
	return nil
}

func releaseFixtureEntries() []setup.ReleaseFileEntry {
	paths := []struct {
		path string
		mode uint32
	}{
		{path: releaseGallerydPath, mode: 0o755},
		{path: "scripts/build-media-stack.sh", mode: 0o755},
		{path: "scripts/carlina-vips", mode: 0o755},
		{path: "scripts/carlina-vipsheader", mode: 0o755},
		{path: "scripts/libraw-capabilities.cpp", mode: 0o644},
		{path: "scripts/vipsheader-fields.c", mode: 0o644},
		{path: releaseWebIndexPath, mode: 0o644},
	}
	entries := make([]setup.ReleaseFileEntry, 0, len(paths))
	for _, value := range paths {
		contents, ok := releaseFixtureContents(value.path)
		if !ok {
			panic("missing release fixture payload")
		}
		entries = append(entries, setup.ReleaseFileEntry{Path: value.path, Mode: value.mode, Length: int64(len(contents)), SHA256: releaseFixtureDigest(contents)})
	}
	sort.Slice(entries, func(first, second int) bool { return entries[first].Path < entries[second].Path })
	return entries
}

func releaseFixtureContents(path string) ([]byte, bool) {
	contents := map[string][]byte{
		releaseGallerydPath:               []byte("gallery\n"),
		"scripts/build-media-stack.sh":    []byte("#!/bin/bash\nexit 0\n"),
		"scripts/carlina-vips":            []byte("#!/bin/bash\nexit 0\n"),
		"scripts/carlina-vipsheader":      []byte("#!/bin/bash\nexit 0\n"),
		"scripts/libraw-capabilities.cpp": []byte("int main() { return 0; }\n"),
		"scripts/vipsheader-fields.c":     []byte("int main() { return 0; }\n"),
		releaseWebIndexPath:               []byte("<!doctype html>\n"),
	}
	value, ok := contents[path]
	return append([]byte(nil), value...), ok
}

func releaseFixtureTreeValid(root string, manifestBytes, signature []byte, manifest setup.ReleaseManifest) bool {
	if contents, err := os.ReadFile(filepath.Join(root, setup.ReleaseManifestFilename)); err != nil || string(contents) != string(manifestBytes) {
		return false
	}
	if contents, err := os.ReadFile(filepath.Join(root, setup.ReleaseManifestSignatureFilename)); err != nil || string(contents) != string(signature) {
		return false
	}
	for _, entry := range manifest.Files {
		contents, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(entry.Path)))
		if err != nil || int64(len(contents)) != entry.Length || releaseFixtureDigest(contents) != entry.SHA256 {
			return false
		}
		info, err := os.Lstat(filepath.Join(root, filepath.FromSlash(entry.Path)))
		if err != nil || !info.Mode().IsRegular() || uint32(info.Mode().Perm()) != entry.Mode {
			return false
		}
	}
	return true
}

func assertReleasePublisherTree(t *testing.T, root string, manifest setup.ReleaseManifest, signature []byte) {
	t.Helper()
	manifestBytes, err := setup.MarshalReleaseManifest(manifest)
	if err != nil || !releaseFixtureTreeValid(root, manifestBytes, signature, manifest) {
		t.Fatalf("published tree is not exact")
	}
}
