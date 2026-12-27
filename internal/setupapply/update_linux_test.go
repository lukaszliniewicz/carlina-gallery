//go:build linux

package setupapply

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/releasetrust"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

const updateRollbackOperation = "44444444-4444-4444-8444-444444444444"

type updateSelectionFixture struct {
	plan            InitialPlan
	publisher       releasePublisherConfig
	current         *setup.ReleaseRecord
	currentManifest setup.ReleaseManifest
	currentBundle   string
	candidate       setup.ReleaseManifest
	candidateBundle string
}

func TestLoadInstalledUpdatePlanAndSelectFreshOperation(t *testing.T) {
	fixture := newUpdateSelectionFixture(t)
	plan, state, err := loadInstalledUpdatePlan(context.Background(), fixture.publisher)
	if err != nil {
		t.Fatal(err)
	}
	if !updateRecordEqual(state.Current, fixture.current) || plan.Authority.Installation.Digest != fixture.plan.Authority.Installation.Digest || plan.Authority.ReleaseState.Generation != 0 {
		t.Fatalf("loaded plan/state = %#v/%#v", plan, state)
	}
	bundle, err := preparePublishSignedRelease(context.Background(), plan, fixture.candidateBundle, fixture.publisher)
	if err != nil {
		t.Fatal(err)
	}
	defer bundle.close()
	prepared := preparedUpdate{bundle: bundle, baseState: state}
	config := updateSelectionConfig(fixture.publisher)
	operationID, progress, err := selectUpdateOperationLocked(context.Background(), plan, prepared, config)
	if err != nil || operationID != transitionSecondOperation || progress != updateNeedsPublish {
		t.Fatalf("operation/progress/error = %q/%d/%v", operationID, progress, err)
	}
}

func TestSelectUpdateOperationResumesCandidateAndAcceptedTarget(t *testing.T) {
	fixture := newUpdateSelectionFixture(t)
	plan, baseState, err := loadInstalledUpdatePlan(context.Background(), fixture.publisher)
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := preparePublishSignedRelease(context.Background(), plan, fixture.candidateBundle, fixture.publisher)
	if err != nil {
		t.Fatal(err)
	}
	defer bundle.close()
	prepared := preparedUpdate{bundle: bundle, baseState: baseState}
	config := updateSelectionConfig(fixture.publisher)

	if _, err := publishSignedReleaseLocked(context.Background(), plan, transitionSecondOperation, fixture.publisher, bundle); err != nil {
		t.Fatalf("publish candidate: %v", err)
	}
	operationID, progress, err := selectUpdateOperationLocked(context.Background(), plan, prepared, config)
	if err != nil || operationID != transitionSecondOperation || progress != updateNeedsPublish {
		t.Fatalf("prepared resume = %q/%d/%v", operationID, progress, err)
	}

	state := readTransitionFixtureState(t, plan)
	for _, phase := range []setup.CandidatePhase{setup.CandidatePhaseSwitched, setup.CandidatePhaseForward, setup.CandidatePhaseReady} {
		state.Candidate = candidateToPhase(t, state.Candidate, phase)
		writeTransitionFixtureState(t, plan, state)
		operationID, progress, err = selectUpdateOperationLocked(context.Background(), plan, prepared, config)
		if err != nil || operationID != transitionSecondOperation || progress != updateNeedsActivation {
			t.Fatalf("%s resume = %q/%d/%v", phase, operationID, progress, err)
		}
	}

	digest := mustPublishDigest(t, fixture.candidate)
	accepted := &setup.ReleaseRecord{Revision: fixture.candidate.Revision, ManifestSHA256: digest, SchemaMin: fixture.candidate.SchemaMin, SchemaMax: fixture.candidate.SchemaMax,
		AcceptedAt: time.Date(2026, 8, 12, 16, 0, 0, 0, time.UTC), OperationID: transitionSecondOperation}
	writeTransitionFixtureState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: state.Generation + 1, Current: accepted, Previous: fixture.current})
	operationID, progress, err = selectUpdateOperationLocked(context.Background(), plan, prepared, config)
	if err != nil || operationID != transitionSecondOperation || progress != updateAccepted {
		t.Fatalf("accepted target = %q/%d/%v", operationID, progress, err)
	}
}

func TestOrdinaryUpdateRecoveryAdmissionIncludesForwardOnly(t *testing.T) {
	for _, test := range []struct {
		phase   setup.CandidatePhase
		purpose setup.CandidatePurpose
		want    bool
	}{
		{phase: setup.CandidatePhaseSwitched, want: true},
		{phase: setup.CandidatePhaseForward, want: true},
		{phase: setup.CandidatePhaseReady, want: true},
		{phase: setup.CandidatePhasePrepared, want: false},
		{phase: setup.CandidatePhaseForward, purpose: setup.CandidatePurposeRestore, want: false},
	} {
		candidate := &setup.CandidateRelease{Phase: test.phase, Purpose: test.purpose}
		if got := ordinaryUpdateRecoveryCandidate(candidate); got != test.want {
			t.Fatalf("ordinary recovery admission phase=%q purpose=%q = %v, want %v", test.phase, test.purpose, got, test.want)
		}
	}
}

func TestSelectUpdateOperationRejectsConcurrentDifferentCandidateAndIncompatibleSchema(t *testing.T) {
	fixture := newUpdateSelectionFixture(t)
	plan, baseState, err := loadInstalledUpdatePlan(context.Background(), fixture.publisher)
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := preparePublishSignedRelease(context.Background(), plan, fixture.candidateBundle, fixture.publisher)
	if err != nil {
		t.Fatal(err)
	}
	defer bundle.close()
	prepared := preparedUpdate{bundle: bundle, baseState: baseState}

	incompatible := updateSelectionConfig(fixture.publisher)
	incompatible.latestSchema = func() (int64, error) { return 2, nil }
	if _, _, err := selectUpdateOperationLocked(context.Background(), plan, prepared, incompatible); !errors.Is(err, ErrConflict) {
		t.Fatalf("incompatible schema error = %v", err)
	}

	different := &setup.CandidateRelease{Revision: "dddddddddddddddddddddddddddddddddddddddd", ManifestSHA256: "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee",
		SchemaMin: 1, SchemaMax: 1, PreparedAt: time.Date(2026, 8, 12, 15, 0, 0, 0, time.UTC), OperationID: "33333333-3333-4333-8333-333333333333", Phase: setup.CandidatePhasePrepared}
	writeTransitionFixtureState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: baseState.Generation + 1, Current: fixture.current, Candidate: different})
	if _, _, err := selectUpdateOperationLocked(context.Background(), plan, prepared, updateSelectionConfig(fixture.publisher)); !errors.Is(err, ErrConflict) {
		t.Fatalf("concurrent candidate error = %v", err)
	}
}

func TestSelectUpdateOperationRejectsHistoricalRestoreCandidate(t *testing.T) {
	fixture := newUpdateSelectionFixture(t)
	plan, baseState, err := loadInstalledUpdatePlan(context.Background(), fixture.publisher)
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := preparePublishSignedRelease(context.Background(), plan, fixture.candidateBundle, fixture.publisher)
	if err != nil {
		t.Fatal(err)
	}
	defer bundle.close()
	if _, err := publishSignedReleaseLocked(context.Background(), plan, transitionSecondOperation, fixture.publisher, bundle); err != nil {
		t.Fatal(err)
	}
	state := readTransitionFixtureState(t, plan)
	state.Candidate.Purpose = setup.CandidatePurposeRestore
	writeTransitionFixtureState(t, plan, state)

	prepared := preparedUpdate{bundle: bundle, baseState: baseState}
	if _, _, err := selectUpdateOperationLocked(context.Background(), plan, prepared, updateSelectionConfig(fixture.publisher)); !errors.Is(err, ErrConflict) {
		t.Fatalf("restore candidate update selection error = %v, want ErrConflict", err)
	}
}

func TestSignedPreviousArtifactBecomesFreshRollbackCandidate(t *testing.T) {
	fixture := newUpdateSelectionFixture(t)
	plan, state, err := loadInstalledUpdatePlan(context.Background(), fixture.publisher)
	if err != nil {
		t.Fatal(err)
	}
	candidateDigest := mustPublishDigest(t, fixture.candidate)
	candidateRecord := &setup.ReleaseRecord{Revision: fixture.candidate.Revision, ManifestSHA256: candidateDigest, SchemaMin: 1, SchemaMax: 1,
		AcceptedAt: time.Date(2026, 8, 12, 16, 0, 0, 0, time.UTC), OperationID: transitionSecondOperation}
	// Publish the future current tree before installing the accepted update
	// fixture; rollback admission must later reuse the already immutable old tree.
	candidateBundle, err := preparePublishSignedRelease(context.Background(), plan, fixture.candidateBundle, fixture.publisher)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishSignedReleaseLocked(context.Background(), plan, transitionSecondOperation, fixture.publisher, candidateBundle); err != nil {
		candidateBundle.close()
		t.Fatal(err)
	}
	candidateBundle.close()
	writeTransitionFixtureState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: state.Generation + 2, Current: candidateRecord, Previous: fixture.current})
	fixture.publisher.now = func() time.Time { return time.Date(2026, 8, 12, 17, 0, 0, 0, time.UTC) }

	config := updateSelectionConfig(fixture.publisher)
	source, err := prepareInstalledRollback(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer source.close()
	prepared, ok := source.opaque.(preparedUpdate)
	if !ok || source.plan.Authority.Installation.Digest != plan.Authority.Installation.Digest {
		t.Fatalf("prepared rollback source = %#v", source)
	}
	config.newOperation = func() (string, error) { return updateRollbackOperation, nil }
	operationID, progress, err := selectUpdateOperationLocked(context.Background(), plan, prepared, config)
	if err != nil || operationID != updateRollbackOperation || progress != updateNeedsPublish {
		t.Fatalf("rollback operation/progress/error = %q/%d/%v", operationID, progress, err)
	}
	if _, err := publishSignedReleaseLocked(context.Background(), plan, operationID, fixture.publisher, prepared.bundle); err != nil {
		t.Fatalf("reserve rollback: %v", err)
	}
	rolled := readTransitionFixtureState(t, plan)
	if rolled.Candidate == nil || rolled.Candidate.Revision != fixture.currentManifest.Revision || rolled.Candidate.OperationID != updateRollbackOperation || rolled.Current.Revision != fixture.candidate.Revision {
		t.Fatalf("rollback state = %#v", rolled)
	}
}

func TestPrepareInstalledRollbackRequiresPreviousOrExactRollbackCandidate(t *testing.T) {
	fixture := newUpdateSelectionFixture(t)
	config := updateSelectionConfig(fixture.publisher)
	if _, err := prepareInstalledRollback(context.Background(), config); !errors.Is(err, ErrConflict) {
		t.Fatalf("missing previous error = %v", err)
	}

	different := &setup.CandidateRelease{Revision: "dddddddddddddddddddddddddddddddddddddddd", ManifestSHA256: "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee",
		SchemaMin: 1, SchemaMax: 1, PreparedAt: time.Date(2026, 8, 12, 15, 0, 0, 0, time.UTC), OperationID: "33333333-3333-4333-8333-333333333333", Phase: setup.CandidatePhaseSwitched}
	writeTransitionFixtureState(t, fixture.plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 3, Current: fixture.current, Previous: &setup.ReleaseRecord{
		Revision: fixture.candidate.Revision, ManifestSHA256: mustPublishDigest(t, fixture.candidate), SchemaMin: 1, SchemaMax: 1,
		AcceptedAt: time.Date(2026, 8, 12, 11, 0, 0, 0, time.UTC), OperationID: updateRollbackOperation,
	}, Candidate: different})
	if _, err := prepareInstalledRollback(context.Background(), config); !errors.Is(err, ErrConflict) {
		t.Fatalf("different candidate error = %v", err)
	}
}

func TestProductionUpdateConfigUsesFixedTrustAndDependencies(t *testing.T) {
	initializer := releaseDatabaseInitializerFunc(func(context.Context, setup.InstallationDocument, *os.File, ReleaseDatabaseSchemaPolicy) (ReleaseDatabaseResult, error) {
		return ReleaseDatabaseResult{}, nil
	})
	config := productionUpdateConfig(initializer)
	if !config.publisher.production || !config.publisher.requireRoot || !reflect.DeepEqual(config.publisher.trustKeys, releasetrust.OfficialPublicKeys()) ||
		config.media.publisher.installation != config.publisher.installation || config.activation.publisher.installation != config.publisher.installation ||
		config.latestSchema == nil || config.newOperation == nil || config.initializer == nil {
		t.Fatalf("production update dependencies are not closed")
	}
}

func newUpdateSelectionFixture(t *testing.T) updateSelectionFixture {
	return newUpdateSelectionFixtureWithCandidateSchema(t, 1, 1)
}

func newUpdateSelectionFixtureWithCandidateSchema(t *testing.T, schemaMin, schemaMax uint32) updateSelectionFixture {
	t.Helper()
	plan, publisher, _, _, _ := newReleasePublisherFixture(t)
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	publisher.trustKeys = map[string]ed25519.PublicKey{plan.Authority.Installation.ReleaseTrustKeyID: public}
	currentManifest, currentBundle := transitionBundle(t, plan, private, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	candidateManifest, candidateBundle := transitionBundleWithSchema(t, plan, private, "cccccccccccccccccccccccccccccccccccccccc", schemaMin, schemaMax)
	publishFixtureRelease(t, plan, publisher, currentBundle, transitionFirstOperation)
	current := &setup.ReleaseRecord{Revision: currentManifest.Revision, ManifestSHA256: mustPublishDigest(t, currentManifest), SchemaMin: 1, SchemaMax: 1,
		AcceptedAt: time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC), OperationID: transitionFirstOperation}
	writeTransitionFixtureState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 2, Current: current})
	publisher.now = func() time.Time { return time.Date(2026, 8, 12, 14, 0, 0, 0, time.UTC) }
	return updateSelectionFixture{plan: plan, publisher: publisher, current: current, currentManifest: currentManifest, currentBundle: filepath.Clean(currentBundle), candidate: candidateManifest, candidateBundle: filepath.Clean(candidateBundle)}
}

func updateSelectionConfig(publisher releasePublisherConfig) updateLinuxConfig {
	return updateLinuxConfig{
		publisher:    publisher,
		latestSchema: func() (int64, error) { return 1, nil },
		newOperation: func() (string, error) { return transitionSecondOperation, nil },
	}
}
