//go:build linux

package setupapply

import (
	"bytes"
	"context"
	"errors"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

func TestNewInitialApplyOperationIDIsCanonicalUUIDv4(t *testing.T) {
	operationID, err := newInitialApplyOperationID(bytes.NewReader(bytes.Repeat([]byte{0xff}, 16)))
	if err != nil {
		t.Fatal(err)
	}
	if operationID != "ffffffff-ffff-4fff-bfff-ffffffffffff" {
		t.Fatalf("operation ID = %q", operationID)
	}
	_, err = setup.SealReleaseState(setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 1,
		Candidate: &setup.CandidateRelease{Revision: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", ManifestSHA256: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			SchemaMin: 15, SchemaMax: 15, PreparedAt: time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC), OperationID: operationID, Phase: setup.CandidatePhasePrepared}})
	if err != nil {
		t.Fatalf("generated operation ID was not accepted: %v", err)
	}
}

func TestSelectInitialApplyOperationLockedReusesOnlyExactStateIdentity(t *testing.T) {
	plan, publisher, sourceDirectory, manifest, _ := newReleasePublisherFixture(t)
	bundle, err := preparePublishSignedRelease(context.Background(), plan, sourceDirectory, publisher)
	if err != nil {
		t.Fatal(err)
	}
	defer bundle.close()

	operation, progress, err := selectInitialApplyOperationLocked(context.Background(), plan, bundle, publisher)
	if err != nil || progress != initialApplyReleaseNeedsPublish || operation == "" {
		t.Fatalf("empty state operation/progress/error = %q/%d/%v", operation, progress, err)
	}

	writePublishState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 1,
		Candidate: &setup.CandidateRelease{Revision: manifest.Revision, ManifestSHA256: bundle.digest, SchemaMin: manifest.SchemaMin, SchemaMax: manifest.SchemaMax,
			PreparedAt: time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC), OperationID: initialApplyTestOperation, Phase: setup.CandidatePhasePrepared}})
	operation, progress, err = selectInitialApplyOperationLocked(context.Background(), plan, bundle, publisher)
	if err != nil || progress != initialApplyReleaseNeedsPublish || operation != initialApplyTestOperation {
		t.Fatalf("prepared operation/progress/error = %q/%d/%v", operation, progress, err)
	}
	for _, phase := range []setup.CandidatePhase{setup.CandidatePhaseSwitched, setup.CandidatePhaseReady} {
		writePublishState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 2,
			Candidate: &setup.CandidateRelease{Revision: manifest.Revision, ManifestSHA256: bundle.digest, SchemaMin: manifest.SchemaMin, SchemaMax: manifest.SchemaMax,
				PreparedAt: time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC), OperationID: initialApplyTestOperation, Phase: phase}})
		operation, progress, err = selectInitialApplyOperationLocked(context.Background(), plan, bundle, publisher)
		if err != nil || progress != initialApplyReleaseNeedsActivation || operation != initialApplyTestOperation {
			t.Fatalf("%s operation/progress/error = %q/%d/%v", phase, operation, progress, err)
		}
	}

	writePublishState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 2,
		Current: &setup.ReleaseRecord{Revision: manifest.Revision, ManifestSHA256: bundle.digest, SchemaMin: manifest.SchemaMin, SchemaMax: manifest.SchemaMax,
			AcceptedAt: time.Date(2026, 8, 12, 12, 1, 0, 0, time.UTC), OperationID: initialApplyTestOperation}})
	operation, progress, err = selectInitialApplyOperationLocked(context.Background(), plan, bundle, publisher)
	if err != nil || progress != initialApplyReleaseAccepted || operation != initialApplyTestOperation {
		t.Fatalf("accepted operation/progress/error = %q/%d/%v", operation, progress, err)
	}

	writePublishState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 3,
		Current: &setup.ReleaseRecord{Revision: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", ManifestSHA256: bundle.digest, SchemaMin: manifest.SchemaMin, SchemaMax: manifest.SchemaMax,
			AcceptedAt: time.Date(2026, 8, 12, 12, 2, 0, 0, time.UTC), OperationID: initialApplyTestOperation}})
	if _, _, err := selectInitialApplyOperationLocked(context.Background(), plan, bundle, publisher); !errors.Is(err, ErrConflict) {
		t.Fatalf("mismatched state error = %v, want ErrConflict", err)
	}
}

func TestConvergeInitialApplyAuthorityLockedPreservesExactResumableState(t *testing.T) {
	for _, test := range []struct {
		name      string
		state     func(setup.ReleaseManifest, string) setup.ReleaseState
		wantError error
	}{
		{name: "genesis", state: func(setup.ReleaseManifest, string) setup.ReleaseState {
			return setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 0}
		}},
		{name: "prepared", state: func(manifest setup.ReleaseManifest, digest string) setup.ReleaseState {
			return initialApplyCandidateState(manifest, digest, setup.CandidatePhasePrepared, 1)
		}},
		{name: "switched", state: func(manifest setup.ReleaseManifest, digest string) setup.ReleaseState {
			return initialApplyCandidateState(manifest, digest, setup.CandidatePhaseSwitched, 2)
		}},
		{name: "ready", state: func(manifest setup.ReleaseManifest, digest string) setup.ReleaseState {
			return initialApplyCandidateState(manifest, digest, setup.CandidatePhaseReady, 3)
		}},
		{name: "accepted", state: func(manifest setup.ReleaseManifest, digest string) setup.ReleaseState {
			return initialApplyAcceptedState(manifest, digest, 4)
		}},
		{name: "mismatched candidate conflicts", state: func(manifest setup.ReleaseManifest, digest string) setup.ReleaseState {
			state := initialApplyCandidateState(manifest, digest, setup.CandidatePhasePrepared, 1)
			state.Candidate.Revision = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
			sealed, err := setup.SealReleaseState(state)
			if err != nil {
				t.Fatal(err)
			}
			return sealed
		}, wantError: ErrConflict},
		{name: "candidate beside current conflicts", state: func(manifest setup.ReleaseManifest, digest string) setup.ReleaseState {
			state := initialApplyCandidateState(manifest, digest, setup.CandidatePhasePrepared, 2)
			state.Current = &setup.ReleaseRecord{Revision: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", ManifestSHA256: "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
				SchemaMin: manifest.SchemaMin, SchemaMax: manifest.SchemaMax, AcceptedAt: time.Date(2026, 8, 12, 11, 0, 0, 0, time.UTC), OperationID: "22222222-2222-4222-8222-222222222222"}
			return state
		}, wantError: ErrConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan, publisher, sourceDirectory, manifest, _ := newReleasePublisherFixture(t)
			digest := mustPublishDigest(t, manifest)
			writePublishState(t, plan, test.state(manifest, digest))
			before, err := os.ReadFile(plan.Authority.Installation.ReleaseStateFile)
			if err != nil {
				t.Fatal(err)
			}
			bundle, err := preparePublishSignedRelease(context.Background(), plan, sourceDirectory, publisher)
			if err != nil {
				t.Fatal(err)
			}
			defer bundle.close()

			lock, err := publisher.acquireLock(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			result, convergeErr := convergeInitialApplyAuthorityLocked(context.Background(), plan, bundle, initialApplyAuthorityConfig(publisher), publisher)
			if closeErr := lock.Close(); closeErr != nil {
				t.Fatal(closeErr)
			}
			if !errors.Is(convergeErr, test.wantError) {
				t.Fatalf("authority convergence error = %v, want %v", convergeErr, test.wantError)
			}
			after, err := os.ReadFile(plan.Authority.Installation.ReleaseStateFile)
			if err != nil || !bytes.Equal(after, before) {
				t.Fatalf("authority convergence reset release state: read=%v equal=%v", err, bytes.Equal(after, before))
			}
			if test.wantError == nil && result != (Result{Installation: StatusUnchanged, ReleaseState: StatusUnchanged, LocalRoots: StatusUnchanged}) {
				t.Fatalf("authority convergence result = %#v", result)
			}
		})
	}
}

func TestInitialApplyRealAuthorityResumesOnlyExactStateBeforeHostStages(t *testing.T) {
	for _, test := range []struct {
		name       string
		state      func(setup.ReleaseManifest, string) setup.ReleaseState
		proof      BootstrapProofResult
		proofError error
		wantError  error
		wantEvents []string
	}{
		{
			name: "prepared",
			state: func(manifest setup.ReleaseManifest, digest string) setup.ReleaseState {
				return initialApplyCandidateState(manifest, digest, setup.CandidatePhasePrepared, 1)
			},
			proof:      BootstrapProofResult{Status: BootstrapProofStatusCreated},
			wantEvents: []string{"source", "preflight", "lock", "authority", "identity", "key", "postgres", "runtime", "operation", "publish", "media", "activation", "proof", "source-close"},
		},
		{
			name: "switched",
			state: func(manifest setup.ReleaseManifest, digest string) setup.ReleaseState {
				return initialApplyCandidateState(manifest, digest, setup.CandidatePhaseSwitched, 2)
			},
			proof:      BootstrapProofResult{Status: BootstrapProofStatusCreated},
			wantEvents: []string{"source", "preflight", "lock", "authority", "identity", "key", "postgres", "runtime", "operation", "activation", "proof", "source-close"},
		},
		{
			name: "ready",
			state: func(manifest setup.ReleaseManifest, digest string) setup.ReleaseState {
				return initialApplyCandidateState(manifest, digest, setup.CandidatePhaseReady, 3)
			},
			proof:      BootstrapProofResult{Status: BootstrapProofStatusCreated},
			wantEvents: []string{"source", "preflight", "lock", "authority", "identity", "key", "postgres", "runtime", "operation", "activation", "proof", "source-close"},
		},
		{
			name: "accepted",
			state: func(manifest setup.ReleaseManifest, digest string) setup.ReleaseState {
				return initialApplyAcceptedState(manifest, digest, 4)
			},
			proof:      BootstrapProofResult{Status: BootstrapProofStatusUnchanged},
			wantEvents: []string{"source", "preflight", "lock", "authority", "identity", "key", "postgres", "runtime", "operation", "proof", "source-close"},
		},
		{
			name: "proof pending accepted",
			state: func(manifest setup.ReleaseManifest, digest string) setup.ReleaseState {
				return initialApplyAcceptedState(manifest, digest, 4)
			},
			proof: BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, proofError: ErrBootstrapPending, wantError: ErrBootstrapPending,
			wantEvents: []string{"source", "preflight", "lock", "authority", "identity", "key", "postgres", "runtime", "operation", "proof", "source-close"},
		},
		{
			name: "mismatched candidate stops before identity",
			state: func(manifest setup.ReleaseManifest, digest string) setup.ReleaseState {
				state := initialApplyCandidateState(manifest, digest, setup.CandidatePhasePrepared, 1)
				state.Candidate.Revision = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
				return state
			},
			wantError:  ErrConflict,
			wantEvents: []string{"source", "preflight", "lock", "authority", "source-close"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan, publisher, sourceDirectory, manifest, _ := newReleasePublisherFixture(t)
			digest := mustPublishDigest(t, manifest)
			writePublishState(t, plan, test.state(manifest, digest))
			before, err := os.ReadFile(plan.Authority.Installation.ReleaseStateFile)
			if err != nil {
				t.Fatal(err)
			}

			var events []string
			locks := 0
			config := initialApplyTestConfig(&events)
			config.prepareSource = func(ctx context.Context, plan InitialPlan, sourceDirectory string) (initialApplySource, error) {
				events = append(events, "source")
				bundle, err := preparePublishSignedRelease(ctx, plan, sourceDirectory, publisher)
				if err != nil {
					return initialApplySource{}, err
				}
				return initialApplySource{opaque: bundle, close: func() { bundle.close(); events = append(events, "source-close") }}, nil
			}
			acquire := publisher.acquireLock
			config.acquireLock = func(ctx context.Context) (initialApplyLock, error) {
				locks++
				events = append(events, "lock")
				return acquire(ctx)
			}
			authority := initialApplyAuthorityConfig(publisher)
			config.persistAuthority = func(ctx context.Context, plan InitialPlan, source initialApplySource) error {
				events = append(events, "authority")
				bundle, ok := source.opaque.(preparedPublishBundle)
				if !ok {
					return ErrUnavailable
				}
				_, err := convergeInitialApplyAuthorityLocked(ctx, plan, bundle, authority, publisher)
				return err
			}
			config.selectOperation = func(ctx context.Context, plan InitialPlan, source initialApplySource) (string, initialApplyReleaseProgress, error) {
				events = append(events, "operation")
				bundle, ok := source.opaque.(preparedPublishBundle)
				if !ok {
					return "", 0, ErrUnavailable
				}
				return selectInitialApplyOperationLocked(ctx, plan, bundle, publisher)
			}
			config.provisionProof = func(context.Context, InitialPlan, string) (BootstrapProofResult, error) {
				events = append(events, "proof")
				return test.proof, test.proofError
			}

			result, runErr := initialApplyWithConfig(context.Background(), plan, sourceDirectory, config)
			if !errors.Is(runErr, test.wantError) {
				t.Fatalf("coordinator error = %v, want %v", runErr, test.wantError)
			}
			if locks != 1 {
				t.Fatalf("lock acquisitions = %d, want 1", locks)
			}
			if !reflect.DeepEqual(events, test.wantEvents) {
				t.Fatalf("coordinator events = %#v, want %#v", events, test.wantEvents)
			}
			after, err := os.ReadFile(plan.Authority.Installation.ReleaseStateFile)
			if err != nil || !bytes.Equal(after, before) {
				t.Fatalf("coordinator reset release state: read=%v equal=%v", err, bytes.Equal(after, before))
			}
			if test.wantError == ErrBootstrapPending && result.Bootstrap != InitialApplyStagePendingRecovery {
				t.Fatalf("pending proof result = %#v", result)
			}
		})
	}
}

func initialApplyAuthorityConfig(publisher releasePublisherConfig) applyConfig {
	return applyConfig{
		installationPath: publisher.installation,
		lockPath:         publisher.lockPath,
		anchor:           publisher.anchor,
		owner:            publisher.root,
		syncFile:         publisher.syncFile,
		syncDirectory:    publisher.syncDirectory,
		renameNoReplace:  publisher.renameNoReplace,
		now:              publisher.now,
	}
}

func initialApplyCandidateState(manifest setup.ReleaseManifest, digest string, phase setup.CandidatePhase, generation uint64) setup.ReleaseState {
	return setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: generation,
		Candidate: &setup.CandidateRelease{Revision: manifest.Revision, ManifestSHA256: digest, SchemaMin: manifest.SchemaMin, SchemaMax: manifest.SchemaMax,
			PreparedAt: time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC), OperationID: initialApplyTestOperation, Phase: phase}}
}

func initialApplyAcceptedState(manifest setup.ReleaseManifest, digest string, generation uint64) setup.ReleaseState {
	return setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: generation,
		Current: &setup.ReleaseRecord{Revision: manifest.Revision, ManifestSHA256: digest, SchemaMin: manifest.SchemaMin, SchemaMax: manifest.SchemaMax,
			AcceptedAt: time.Date(2026, 8, 12, 12, 1, 0, 0, time.UTC), OperationID: initialApplyTestOperation}}
}
