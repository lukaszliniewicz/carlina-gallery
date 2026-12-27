//go:build linux

package setupapply

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

type releaseDatabaseInitializerFunc func(context.Context, setup.InstallationDocument, *os.File, ReleaseDatabaseSchemaPolicy) (ReleaseDatabaseResult, error)

func (function releaseDatabaseInitializerFunc) InitializeReleaseDatabase(ctx context.Context, document setup.InstallationDocument, candidate *os.File, policy ReleaseDatabaseSchemaPolicy) (ReleaseDatabaseResult, error) {
	return function(ctx, document, candidate, policy)
}

type releaseDatabaseProbeFunc func(context.Context, setup.InstallationDocument, *os.File, ReleaseDatabaseSchemaPolicy) (ReleaseDatabaseResult, error)

func (function releaseDatabaseProbeFunc) ProbeReleaseDatabase(ctx context.Context, document setup.InstallationDocument, candidate *os.File, policy ReleaseDatabaseSchemaPolicy) (ReleaseDatabaseResult, error) {
	return function(ctx, document, candidate, policy)
}

func TestReleaseDatabaseSchemaPolicySeparatesStartTargetAndForwardResume(t *testing.T) {
	legacy := ReleaseDatabaseSchemaPolicy{CandidateMinimum: 45, CandidateMaximum: 57, HasAcceptedCurrent: true, CurrentMinimum: 24, CurrentMaximum: 45}
	if !legacy.Valid() || !legacy.AcceptsPredecessorSafeStart(45) || legacy.AcceptsPredecessorSafeStart(46) || legacy.AcceptsCandidateTarget(57) || legacy.AcceptsForwardResume(46) {
		t.Fatalf("legacy policy boundaries are not intersection-safe: %#v", legacy)
	}
	forward := legacy
	forward.ForwardAware = true
	if !forward.AcceptsPredecessorSafeStart(45) || forward.AcceptsPredecessorSafeStart(46) || !forward.AcceptsCandidateTarget(57) || !forward.AcceptsForwardResume(46) || forward.AcceptsForwardResume(58) {
		t.Fatalf("forward policy boundaries are not explicit: %#v", forward)
	}
}

func TestReleaseDatabaseSchemaPolicyUsesForwardEncodingOnlyWhenRequired(t *testing.T) {
	current := &setup.ReleaseRecord{Revision: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", ManifestSHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", SchemaMin: 24, SchemaMax: 45}
	candidate := &setup.CandidateRelease{Revision: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", ManifestSHA256: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", SchemaMin: 45, SchemaMax: 45, Phase: setup.CandidatePhaseSwitched}
	state := setup.ReleaseState{Current: current, Candidate: candidate}
	policy, ok := releaseDatabaseSchemaPolicy(state)
	if !ok || policy.ForwardAware {
		t.Fatalf("non-forward policy = %#v, %v", policy, ok)
	}
	state.Candidate.SchemaMax = 57
	policy, ok = releaseDatabaseSchemaPolicy(state)
	if !ok || !policy.ForwardAware {
		t.Fatalf("expanded policy = %#v, %v", policy, ok)
	}
	state.Candidate.SchemaMax = 45
	state.Candidate.Phase = setup.CandidatePhaseForward
	policy, ok = releaseDatabaseSchemaPolicy(state)
	if !ok || !policy.ForwardAware {
		t.Fatalf("forward-state policy = %#v, %v", policy, ok)
	}
}

func TestInitializeSwitchedReleaseDatabaseFirstInstallAndRerun(t *testing.T) {
	plan, publisher, bundle, manifest, _ := newReleasePublisherFixture(t)
	operationID := transitionFirstOperation
	publishFixtureRelease(t, plan, publisher, bundle, operationID)
	if _, err := switchPreparedReleaseWithConfig(context.Background(), plan, operationID, newTransitionConfig(publisher)); err != nil {
		t.Fatal(err)
	}
	before := readReleaseDatabaseStateBytes(t, plan)
	calls := 0
	initializer := releaseDatabaseInitializerFunc(func(_ context.Context, document setup.InstallationDocument, candidate *os.File, policy ReleaseDatabaseSchemaPolicy) (ReleaseDatabaseResult, error) {
		calls++
		if document.Digest != plan.Authority.Installation.Digest || policy != (ReleaseDatabaseSchemaPolicy{CandidateMinimum: manifest.SchemaMin, CandidateMaximum: manifest.SchemaMax}) || candidate == nil {
			t.Fatal("initializer received values outside sealed candidate state")
		}
		var stat unix.Stat_t
		if err := unix.Fstat(int(candidate.Fd()), &stat); err != nil || !validReleaseDatabaseExecutable(stat, manifest.Files[0], publisher.root) {
			t.Fatalf("candidate descriptor is not the signed galleryd: %v", err)
		}
		return ReleaseDatabaseResult{SchemaVersion: manifest.SchemaMin}, nil
	})
	config := releaseDatabaseConfig{publisher: publisher}
	result, err := initializeSwitchedReleaseDatabaseWithConfig(context.Background(), plan, operationID, initializer, config)
	if err != nil || result != (ReleaseDatabaseResult{SchemaVersion: manifest.SchemaMin}) || calls != 1 {
		t.Fatalf("first initialize result=%#v err=%v calls=%d", result, err, calls)
	}
	if after := readReleaseDatabaseStateBytes(t, plan); !bytes.Equal(after, before) {
		t.Fatal("database initialization changed release state")
	}
	result, err = initializeSwitchedReleaseDatabaseWithConfig(context.Background(), plan, operationID, initializer, config)
	if err != nil || result != (ReleaseDatabaseResult{SchemaVersion: manifest.SchemaMin}) || calls != 2 {
		t.Fatalf("rerun result=%#v err=%v calls=%d", result, err, calls)
	}
}

func TestInitializeSwitchedReleaseDatabaseUpdatePolicyAndLock(t *testing.T) {
	plan, transition, current, candidate := newTransitionUpdateFixture(t)
	if err := os.Symlink(transitionRelativeTarget(t, plan, current.Revision), plan.Authority.Installation.CurrentReleaseLink); err != nil {
		t.Fatal(err)
	}
	if _, err := switchPreparedReleaseWithConfig(context.Background(), plan, transitionSecondOperation, transition); err != nil {
		t.Fatal(err)
	}
	config := releaseDatabaseConfig{publisher: transition.publisher}
	initializer := releaseDatabaseInitializerFunc(func(_ context.Context, _ setup.InstallationDocument, _ *os.File, policy ReleaseDatabaseSchemaPolicy) (ReleaseDatabaseResult, error) {
		want := ReleaseDatabaseSchemaPolicy{
			CandidateMinimum: candidate.SchemaMin, CandidateMaximum: candidate.SchemaMax,
			HasAcceptedCurrent: true, CurrentMinimum: current.SchemaMin, CurrentMaximum: current.SchemaMax,
		}
		if policy != want {
			t.Fatalf("policy=%#v want=%#v", policy, want)
		}
		fd, err := unix.Open(config.publisher.lockPath, unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer unix.Close(fd) //nolint:errcheck
		if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
			t.Fatalf("setup lock was not held during initializer: %v", err)
		}
		return ReleaseDatabaseResult{SchemaVersion: candidate.SchemaMin}, nil
	})
	result, err := initializeSwitchedReleaseDatabaseWithConfig(context.Background(), plan, transitionSecondOperation, initializer, config)
	if err != nil || result != (ReleaseDatabaseResult{SchemaVersion: candidate.SchemaMin}) {
		t.Fatalf("update result=%#v err=%v", result, err)
	}
}

func TestInitializeSwitchedReleaseDatabaseRejectsStateTreeLinkAndExecutableChanges(t *testing.T) {
	tests := []struct {
		name   string
		adjust func(t *testing.T, plan InitialPlan, config *releaseDatabaseConfig)
	}{
		{
			name: "wrong operation",
			adjust: func(t *testing.T, _ InitialPlan, config *releaseDatabaseConfig) {
				t.Helper()
				config.publisher.trustKeys = nil
			},
		},
		{
			name: "prepared phase",
			adjust: func(t *testing.T, plan InitialPlan, _ *releaseDatabaseConfig) {
				t.Helper()
				state := readTransitionFixtureState(t, plan)
				writeTransitionFixtureState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: state.Generation + 1, Candidate: candidateToPhase(t, state.Candidate, setup.CandidatePhasePrepared)})
			},
		},
		{
			name: "historical restore purpose",
			adjust: func(t *testing.T, plan InitialPlan, _ *releaseDatabaseConfig) {
				t.Helper()
				state := readTransitionFixtureState(t, plan)
				state.Candidate.Purpose = setup.CandidatePurposeRestore
				writeTransitionFixtureState(t, plan, state)
			},
		},
		{
			name: "unexpected link",
			adjust: func(t *testing.T, plan InitialPlan, _ *releaseDatabaseConfig) {
				t.Helper()
				if err := os.Remove(plan.Authority.Installation.CurrentReleaseLink); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("/unrelated", plan.Authority.Installation.CurrentReleaseLink); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "bad signature",
			adjust: func(t *testing.T, plan InitialPlan, _ *releaseDatabaseConfig) {
				t.Helper()
				state := readTransitionFixtureState(t, plan)
				if err := os.WriteFile(filepath.Join(plan.Authority.Installation.ReleaseRoot, state.Candidate.Revision, setup.ReleaseManifestSignatureFilename), make([]byte, 64), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "tree hash mismatch",
			adjust: func(t *testing.T, plan InitialPlan, _ *releaseDatabaseConfig) {
				t.Helper()
				state := readTransitionFixtureState(t, plan)
				if err := os.WriteFile(filepath.Join(plan.Authority.Installation.ReleaseRoot, state.Candidate.Revision, releaseDatabaseGallerydPath), []byte("tampered\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "galleryd mode mismatch",
			adjust: func(t *testing.T, plan InitialPlan, _ *releaseDatabaseConfig) {
				t.Helper()
				state := readTransitionFixtureState(t, plan)
				if err := os.Chmod(filepath.Join(plan.Authority.Installation.ReleaseRoot, state.Candidate.Revision, releaseDatabaseGallerydPath), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "hash race",
			adjust: func(t *testing.T, plan InitialPlan, config *releaseDatabaseConfig) {
				t.Helper()
				config.beforeCandidateHash = func() {
					state := readTransitionFixtureState(t, plan)
					path := filepath.Join(plan.Authority.Installation.ReleaseRoot, state.Candidate.Revision, releaseDatabaseGallerydPath)
					contents, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, []byte(strings.Repeat("x", len(contents))), 0o755); err != nil {
						t.Fatal(err)
					}
				}
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			plan, publisher, bundle, _, _ := newReleasePublisherFixture(t)
			publishFixtureRelease(t, plan, publisher, bundle, transitionFirstOperation)
			if _, err := switchPreparedReleaseWithConfig(context.Background(), plan, transitionFirstOperation, newTransitionConfig(publisher)); err != nil {
				t.Fatal(err)
			}
			config := releaseDatabaseConfig{publisher: publisher}
			test.adjust(t, plan, &config)
			called := false
			initializer := releaseDatabaseInitializerFunc(func(context.Context, setup.InstallationDocument, *os.File, ReleaseDatabaseSchemaPolicy) (ReleaseDatabaseResult, error) {
				called = true
				return ReleaseDatabaseResult{SchemaVersion: 1}, nil
			})
			operationID := transitionFirstOperation
			if test.name == "wrong operation" {
				operationID = transitionSecondOperation
			}
			if _, err := initializeSwitchedReleaseDatabaseWithConfig(context.Background(), plan, operationID, initializer, config); !errors.Is(err, ErrConflict) || called {
				t.Fatalf("initialize error=%v callback=%v", err, called)
			}
		})
	}
}

func TestInitializeSwitchedReleaseDatabaseRejectsUnexpectedResultWithoutStateMutation(t *testing.T) {
	plan, publisher, bundle, _, _ := newReleasePublisherFixture(t)
	publishFixtureRelease(t, plan, publisher, bundle, transitionFirstOperation)
	if _, err := switchPreparedReleaseWithConfig(context.Background(), plan, transitionFirstOperation, newTransitionConfig(publisher)); err != nil {
		t.Fatal(err)
	}
	before := readReleaseDatabaseStateBytes(t, plan)
	initializer := releaseDatabaseInitializerFunc(func(context.Context, setup.InstallationDocument, *os.File, ReleaseDatabaseSchemaPolicy) (ReleaseDatabaseResult, error) {
		return ReleaseDatabaseResult{SchemaVersion: 2}, nil
	})
	if _, err := initializeSwitchedReleaseDatabaseWithConfig(context.Background(), plan, transitionFirstOperation, initializer, releaseDatabaseConfig{publisher: publisher}); !errors.Is(err, ErrConflict) {
		t.Fatalf("unexpected schema result error=%v", err)
	}
	if after := readReleaseDatabaseStateBytes(t, plan); !bytes.Equal(after, before) {
		t.Fatal("failed initialization changed release state")
	}
}

func TestInitializeSwitchedReleaseDatabaseRejectsSignedLegacyV2BeforeInitializer(t *testing.T) {
	plan, publisher, _, manifest, _ := newReleasePublisherFixture(t)
	private := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{9}, ed25519.SeedSize))
	public := private.Public().(ed25519.PublicKey)
	publisher.trustKeys = map[string]ed25519.PublicKey{
		plan.Authority.Installation.ReleaseTrustKeyID: public,
	}
	legacy := manifest
	legacy.RuntimeContract = setup.ReleaseRuntimeContractV2
	legacyBytes, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	signature := ed25519.Sign(private, legacyBytes)
	if !ed25519.Verify(public, legacyBytes, signature) {
		t.Fatal("legacy fixture signature did not verify")
	}
	if err := convergePublishReleaseLayout(context.Background(), plan.Authority.Installation.ReleaseRoot, publisher); err != nil {
		t.Fatal(err)
	}
	if err := writeReleaseFixtureBundle(filepath.Join(plan.Authority.Installation.ReleaseRoot, legacy.Revision), legacy, legacyBytes, signature); err != nil {
		t.Fatal(err)
	}
	writeTransitionFixtureState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 1,
		Candidate: &setup.CandidateRelease{Revision: legacy.Revision, ManifestSHA256: releaseFixtureDigest(legacyBytes), SchemaMin: legacy.SchemaMin, SchemaMax: legacy.SchemaMax,
			PreparedAt: publisher.now().UTC(), OperationID: transitionFirstOperation, Phase: setup.CandidatePhaseSwitched}})
	if err := os.Symlink(transitionRelativeTarget(t, plan, legacy.Revision), plan.Authority.Installation.CurrentReleaseLink); err != nil {
		t.Fatal(err)
	}
	calls := 0
	initializer := releaseDatabaseInitializerFunc(func(context.Context, setup.InstallationDocument, *os.File, ReleaseDatabaseSchemaPolicy) (ReleaseDatabaseResult, error) {
		calls++
		return ReleaseDatabaseResult{SchemaVersion: legacy.SchemaMin}, nil
	})
	if _, err := initializeSwitchedReleaseDatabaseWithConfig(context.Background(), plan, transitionFirstOperation, initializer, releaseDatabaseConfig{publisher: publisher}); !errors.Is(err, ErrConflict) {
		t.Fatalf("legacy v1 initialize error = %v", err)
	}
	if calls != 0 {
		t.Fatalf("legacy v1 reached initializer %d times", calls)
	}
}

func readReleaseDatabaseStateBytes(t *testing.T, plan InitialPlan) []byte {
	t.Helper()
	contents, err := os.ReadFile(plan.Authority.Installation.ReleaseStateFile)
	if err != nil {
		t.Fatal(err)
	}
	return contents
}
