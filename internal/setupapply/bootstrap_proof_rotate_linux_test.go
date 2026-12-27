//go:build linux

package setupapply

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

const bootstrapProofRotatedFixtureToken = "RRRRRRRRRRRRRRRRRRRRRRRRRRRRRRRRRRRRRRRRRRR"

type bootstrapProofRotatorFuncs struct {
	rotate func(context.Context, setup.InstallationDocument, *os.File, *os.File) (BootstrapProofIssueResult, error)
	verify func(context.Context, setup.InstallationDocument, *os.File, *os.File) (BootstrapProofVerificationResult, error)
}

func (rotator bootstrapProofRotatorFuncs) RotateBootstrapProof(ctx context.Context, document setup.InstallationDocument, executable, sink *os.File) (BootstrapProofIssueResult, error) {
	return rotator.rotate(ctx, document, executable, sink)
}

func (rotator bootstrapProofRotatorFuncs) VerifyBootstrapProof(ctx context.Context, document setup.InstallationDocument, executable, proof *os.File) (BootstrapProofVerificationResult, error) {
	return rotator.verify(ctx, document, executable, proof)
}

func TestRotateInstalledBootstrapProofReplacesExpiredArtifactAndPreservesState(t *testing.T) {
	fixture := newBootstrapProofFixture(t)
	if err := os.WriteFile(fixture.proofPath(), []byte(bootstrapProofFixtureToken), bootstrapProofMode); err != nil {
		t.Fatal(err)
	}
	stateBefore, err := os.ReadFile(fixture.plan.Authority.Installation.ReleaseStateFile)
	if err != nil {
		t.Fatal(err)
	}
	rotateCalls := 0
	verifyCalls := 0
	rotator := bootstrapProofRotatorFuncs{
		rotate: func(ctx context.Context, document setup.InstallationDocument, executable, sink *os.File) (BootstrapProofIssueResult, error) {
			rotateCalls++
			if ctx.Err() != nil || document.Digest == "" || executable == nil || sink == nil {
				t.Fatal("rotation did not receive protected authority")
			}
			if _, err := sink.Write([]byte(bootstrapProofRotatedFixtureToken)); err != nil {
				t.Fatal(err)
			}
			return BootstrapProofIssueResult{Status: BootstrapProofIssueStatusIssued}, nil
		},
		verify: func(_ context.Context, _ setup.InstallationDocument, _ *os.File, proof *os.File) (BootstrapProofVerificationResult, error) {
			verifyCalls++
			contents, err := readBootstrapProofFD(int(proof.Fd()))
			defer clearBootstrapProof(contents)
			if err != nil || string(contents) != bootstrapProofRotatedFixtureToken {
				t.Fatalf("verifier received wrong proof evidence: %v", err)
			}
			return BootstrapProofVerificationResult{Status: BootstrapProofVerificationStatusUsable}, nil
		},
	}
	result, err := rotateInstalledBootstrapProofWithConfig(context.Background(), rotator, fixture.config)
	if err != nil || result.Status != BootstrapProofStatusCreated || rotateCalls != 1 || verifyCalls != 1 {
		t.Fatalf("rotate result=%#v err=%v rotate=%d verify=%d", result, err, rotateCalls, verifyCalls)
	}
	assertBootstrapProofArtifact(t, fixture.proofPath(), fixture.config.publisher.root, bootstrapProofRotatedFixtureToken)
	if _, err := os.Lstat(filepath.Join(fixture.plan.Authority.Installation.RecoveryDirectory, bootstrapProofRotationTemporaryName(fixture.operationID))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rotation temporary remains: %v", err)
	}
	stateAfter, err := os.ReadFile(fixture.plan.Authority.Installation.ReleaseStateFile)
	if err != nil || !bytes.Equal(stateBefore, stateAfter) {
		t.Fatalf("rotation changed release state: %v", err)
	}
}

func TestRotateInstalledBootstrapProofResumesUsableTempAndSupersedesPartialTemp(t *testing.T) {
	for _, test := range []struct {
		name        string
		temporary   string
		wantRotates int
	}{
		{name: "complete usable", temporary: bootstrapProofRotatedFixtureToken, wantRotates: 0},
		{name: "partial explicit supersede", temporary: "partial", wantRotates: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newBootstrapProofFixture(t)
			if err := os.WriteFile(fixture.proofPath(), []byte(bootstrapProofFixtureToken), bootstrapProofMode); err != nil {
				t.Fatal(err)
			}
			temporaryPath := filepath.Join(fixture.plan.Authority.Installation.RecoveryDirectory, bootstrapProofRotationTemporaryName(fixture.operationID))
			if err := os.WriteFile(temporaryPath, []byte(test.temporary), bootstrapProofMode); err != nil {
				t.Fatal(err)
			}
			rotates := 0
			rotator := bootstrapProofRotatorFuncs{
				rotate: func(_ context.Context, _ setup.InstallationDocument, _ *os.File, sink *os.File) (BootstrapProofIssueResult, error) {
					rotates++
					if _, err := sink.Write([]byte(bootstrapProofRotatedFixtureToken)); err != nil {
						t.Fatal(err)
					}
					return BootstrapProofIssueResult{Status: BootstrapProofIssueStatusIssued}, nil
				},
				verify: func(_ context.Context, _ setup.InstallationDocument, _ *os.File, proof *os.File) (BootstrapProofVerificationResult, error) {
					contents, err := readBootstrapProofFD(int(proof.Fd()))
					defer clearBootstrapProof(contents)
					if err != nil || string(contents) != bootstrapProofRotatedFixtureToken {
						return BootstrapProofVerificationResult{Status: BootstrapProofVerificationStatusPending}, nil
					}
					return BootstrapProofVerificationResult{Status: BootstrapProofVerificationStatusUsable}, nil
				},
			}
			result, err := rotateInstalledBootstrapProofWithConfig(context.Background(), rotator, fixture.config)
			if err != nil || result.Status != BootstrapProofStatusCreated || rotates != test.wantRotates {
				t.Fatalf("resume result=%#v err=%v rotates=%d", result, err, rotates)
			}
			assertBootstrapProofArtifact(t, fixture.proofPath(), fixture.config.publisher.root, bootstrapProofRotatedFixtureToken)
			if _, err := os.Lstat(temporaryPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("rotation temporary remains: %v", err)
			}
		})
	}
}

func TestRotateInstalledBootstrapProofClosedAndPreflightFailuresDoNotReplaceArtifact(t *testing.T) {
	fixture := newBootstrapProofFixture(t)
	if err := os.WriteFile(fixture.proofPath(), []byte(bootstrapProofFixtureToken), bootstrapProofMode); err != nil {
		t.Fatal(err)
	}
	rotator := bootstrapProofRotatorFuncs{
		rotate: func(context.Context, setup.InstallationDocument, *os.File, *os.File) (BootstrapProofIssueResult, error) {
			return BootstrapProofIssueResult{Status: BootstrapProofIssueStatusClosed}, nil
		},
		verify: func(context.Context, setup.InstallationDocument, *os.File, *os.File) (BootstrapProofVerificationResult, error) {
			return BootstrapProofVerificationResult{Status: BootstrapProofVerificationStatusPending}, nil
		},
	}
	result, err := rotateInstalledBootstrapProofWithConfig(context.Background(), rotator, fixture.config)
	if err != nil || result.Status != BootstrapProofStatusClosed {
		t.Fatalf("closed rotation = %#v, %v", result, err)
	}
	assertBootstrapProofArtifact(t, fixture.proofPath(), fixture.config.publisher.root, bootstrapProofFixtureToken)

	fixture = newBootstrapProofFixture(t)
	state := readTransitionFixtureState(t, fixture.plan)
	state.Candidate = &setup.CandidateRelease{
		Revision: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", ManifestSHA256: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		SchemaMin: state.Current.SchemaMin, SchemaMax: state.Current.SchemaMax, PreparedAt: state.Current.AcceptedAt.Add(time.Second), OperationID: transitionSecondOperation,
		Phase: setup.CandidatePhasePrepared,
	}
	writeTransitionFixtureState(t, fixture.plan, state)
	rotates := 0
	rotator.rotate = func(context.Context, setup.InstallationDocument, *os.File, *os.File) (BootstrapProofIssueResult, error) {
		rotates++
		return BootstrapProofIssueResult{}, nil
	}
	if _, err := rotateInstalledBootstrapProofWithConfig(context.Background(), rotator, fixture.config); !errors.Is(err, ErrConflict) || rotates != 0 {
		t.Fatalf("candidate preflight error=%v rotates=%d", err, rotates)
	}
}

func TestRotateInstalledBootstrapProofPostRenameSyncAmbiguityDoesNotRotateAgain(t *testing.T) {
	fixture := newBootstrapProofFixture(t)
	if err := os.WriteFile(fixture.proofPath(), []byte(bootstrapProofFixtureToken), bootstrapProofMode); err != nil {
		t.Fatal(err)
	}
	originalSync := fixture.config.publisher.syncDirectory
	recoverySyncs := 0
	failed := false
	fixture.config.publisher.syncDirectory = func(fd int) error {
		link, _ := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
		if link == fixture.plan.Authority.Installation.RecoveryDirectory {
			recoverySyncs++
			// Empty sink, recovery hard link, then post-rename acknowledgement.
			if recoverySyncs == 3 && !failed {
				failed = true
				return errors.New("post-rename sync ambiguity")
			}
		}
		return originalSync(fd)
	}
	rotates := 0
	rotator := bootstrapProofRotatorFuncs{
		rotate: func(_ context.Context, _ setup.InstallationDocument, _ *os.File, sink *os.File) (BootstrapProofIssueResult, error) {
			rotates++
			if _, err := sink.Write([]byte(bootstrapProofRotatedFixtureToken)); err != nil {
				t.Fatal(err)
			}
			return BootstrapProofIssueResult{Status: BootstrapProofIssueStatusIssued}, nil
		},
		verify: func(context.Context, setup.InstallationDocument, *os.File, *os.File) (BootstrapProofVerificationResult, error) {
			return BootstrapProofVerificationResult{Status: BootstrapProofVerificationStatusUsable}, nil
		},
	}
	result, err := rotateInstalledBootstrapProofWithConfig(context.Background(), rotator, fixture.config)
	if !errors.Is(err, ErrUnavailable) || result.Status != "" || rotates != 1 || !failed {
		t.Fatalf("ambiguous rotation result=%#v err=%v rotates=%d syncs=%d", result, err, rotates, recoverySyncs)
	}
	assertBootstrapProofArtifact(t, fixture.proofPath(), fixture.config.publisher.root, bootstrapProofRotatedFixtureToken)
	recoveryPath := filepath.Join(fixture.plan.Authority.Installation.RecoveryDirectory, bootstrapProofRotationRecoveryName(fixture.operationID))
	assertBootstrapProofArtifact(t, recoveryPath, fixture.config.publisher.root, bootstrapProofRotatedFixtureToken)

	result, err = rotateInstalledBootstrapProofWithConfig(context.Background(), rotator, fixture.config)
	if err != nil || result.Status != BootstrapProofStatusCreated || rotates != 1 {
		t.Fatalf("ambiguous retry result=%#v err=%v rotates=%d", result, err, rotates)
	}
	assertBootstrapProofArtifact(t, fixture.proofPath(), fixture.config.publisher.root, bootstrapProofRotatedFixtureToken)
	if _, err := os.Lstat(recoveryPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recovery receipt remains after acknowledged retry: %v", err)
	}
}
