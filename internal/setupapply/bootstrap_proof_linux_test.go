//go:build linux

package setupapply

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

const bootstrapProofFixtureToken = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

type bootstrapProofIssuerFunc func(context.Context, setup.InstallationDocument, *os.File, *os.File) (BootstrapProofIssueResult, error)

func (function bootstrapProofIssuerFunc) IssueBootstrapProof(ctx context.Context, document setup.InstallationDocument, executable, sink *os.File) (BootstrapProofIssueResult, error) {
	return function(ctx, document, executable, sink)
}

func (function bootstrapProofIssuerFunc) VerifyBootstrapProof(context.Context, setup.InstallationDocument, *os.File, *os.File) (BootstrapProofVerificationResult, error) {
	return BootstrapProofVerificationResult{Status: BootstrapProofVerificationStatusUsable}, nil
}

type bootstrapProofVerificationFunc func(context.Context, setup.InstallationDocument, *os.File, *os.File) (BootstrapProofVerificationResult, error)

type bootstrapProofIssuerWithVerification struct {
	issue  bootstrapProofIssuerFunc
	verify bootstrapProofVerificationFunc
}

func (issuer bootstrapProofIssuerWithVerification) IssueBootstrapProof(ctx context.Context, document setup.InstallationDocument, executable, sink *os.File) (BootstrapProofIssueResult, error) {
	return issuer.issue(ctx, document, executable, sink)
}

func (issuer bootstrapProofIssuerWithVerification) VerifyBootstrapProof(ctx context.Context, document setup.InstallationDocument, executable, proof *os.File) (BootstrapProofVerificationResult, error) {
	return issuer.verify(ctx, document, executable, proof)
}

type bootstrapProofFixture struct {
	plan        InitialPlan
	config      bootstrapProofConfig
	operationID string
	current     *setup.ReleaseRecord
}

func newBootstrapProofFixture(t *testing.T) bootstrapProofFixture {
	t.Helper()
	plan, publisher, bundle, _, _ := newReleasePublisherFixture(t)
	publishFixtureRelease(t, plan, publisher, bundle, transitionFirstOperation)
	state := readTransitionFixtureState(t, plan)
	if state.Candidate == nil {
		t.Fatal("fixture did not reserve candidate")
	}
	current := &setup.ReleaseRecord{
		Revision:       state.Candidate.Revision,
		ManifestSHA256: state.Candidate.ManifestSHA256,
		SchemaMin:      state.Candidate.SchemaMin,
		SchemaMax:      state.Candidate.SchemaMax,
		AcceptedAt:     publisher.now().UTC().Add(time.Second),
		OperationID:    state.Candidate.OperationID,
	}
	writeTransitionFixtureState(t, plan, setup.ReleaseState{
		Version: setup.ReleaseStateVersion, Generation: state.Generation + 1, Current: current,
	})
	if err := os.Symlink(transitionRelativeTarget(t, plan, current.Revision), plan.Authority.Installation.CurrentReleaseLink); err != nil {
		t.Fatal(err)
	}
	return bootstrapProofFixture{
		plan:        plan,
		operationID: current.OperationID,
		current:     current,
		config: bootstrapProofConfig{
			publisher: publisher,
			openSink:  openBootstrapProofSink,
			link: func(oldParent int, oldName string, newParent int, newName string) error {
				return unix.Linkat(oldParent, oldName, newParent, newName, 0)
			},
			unlink: func(parent int, name string) error {
				return unix.Unlinkat(parent, name, 0)
			},
		},
	}
}

func (fixture bootstrapProofFixture) proofPath() string {
	return filepath.Join(fixture.plan.Authority.Installation.RecoveryDirectory, bootstrapProofFilename)
}

func (fixture bootstrapProofFixture) temporaryPath() string {
	return filepath.Join(fixture.plan.Authority.Installation.RecoveryDirectory, bootstrapProofTemporaryName(fixture.operationID))
}

func issueFixtureBootstrapProof(t *testing.T, calls *int) BootstrapProofIssuer {
	t.Helper()
	return bootstrapProofIssuerFunc(func(ctx context.Context, document setup.InstallationDocument, executable, sink *os.File) (BootstrapProofIssueResult, error) {
		*calls = *calls + 1
		if ctx.Err() != nil || executable == nil || sink == nil || document.Digest == "" {
			t.Fatal("issuer received invalid protected descriptors")
		}
		if _, err := sink.Write([]byte(bootstrapProofFixtureToken)); err != nil {
			t.Fatal(err)
		}
		if err := sink.Sync(); err != nil {
			t.Fatal(err)
		}
		return BootstrapProofIssueResult{Status: BootstrapProofIssueStatusIssued}, nil
	})
}

func TestProvisionBootstrapProofIssuesPublishesAndReruns(t *testing.T) {
	fixture := newBootstrapProofFixture(t)
	before, err := os.ReadFile(fixture.plan.Authority.Installation.ReleaseStateFile)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	result, err := provisionBootstrapProofWithConfig(context.Background(), fixture.plan, fixture.operationID, issueFixtureBootstrapProof(t, &calls), fixture.config)
	if err != nil || result != (BootstrapProofResult{Status: BootstrapProofStatusCreated}) || calls != 1 {
		t.Fatalf("initial provision = %#v, %v, calls=%d", result, err, calls)
	}
	assertBootstrapProofArtifact(t, fixture.proofPath(), fixture.config.publisher.root, bootstrapProofFixtureToken)
	beforeInfo, err := os.Lstat(fixture.proofPath())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(fixture.temporaryPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary remains after publication: %v", err)
	}
	if after, err := os.ReadFile(fixture.plan.Authority.Installation.ReleaseStateFile); err != nil || !bytes.Equal(after, before) {
		t.Fatalf("bootstrap proof changed release state: %v", err)
	}
	result, err = provisionBootstrapProofWithConfig(context.Background(), fixture.plan, fixture.operationID, issueFixtureBootstrapProof(t, &calls), fixture.config)
	if err != nil || result != (BootstrapProofResult{Status: BootstrapProofStatusUnchanged}) || calls != 1 {
		t.Fatalf("rerun provision = %#v, %v, calls=%d", result, err, calls)
	}
	afterInfo, err := os.Lstat(fixture.proofPath())
	if err != nil || !os.SameFile(beforeInfo, afterInfo) || !beforeInfo.ModTime().Equal(afterInfo.ModTime()) {
		t.Fatalf("exact rerun changed immutable proof artifact: before=%#v after=%#v err=%v", beforeInfo, afterInfo, err)
	}
}

func TestProvisionBootstrapProofPreflightRejectsBeforeSinkOrIssuer(t *testing.T) {
	for _, test := range []struct {
		name   string
		adjust func(t *testing.T, fixture *bootstrapProofFixture)
	}{
		{name: "wrong operation", adjust: func(_ *testing.T, fixture *bootstrapProofFixture) { fixture.operationID = transitionSecondOperation }},
		{name: "candidate remains", adjust: func(t *testing.T, fixture *bootstrapProofFixture) {
			state := readTransitionFixtureState(t, fixture.plan)
			writeTransitionFixtureState(t, fixture.plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: state.Generation + 1,
				Current: fixture.current, Candidate: &setup.CandidateRelease{Revision: strings.Repeat("b", 40), ManifestSHA256: strings.Repeat("b", 64), SchemaMin: fixture.current.SchemaMin, SchemaMax: fixture.current.SchemaMax,
					PreparedAt: fixture.current.AcceptedAt.Add(time.Second), OperationID: transitionSecondOperation, Phase: setup.CandidatePhasePrepared}})
		}},
		{name: "wrong link", adjust: func(t *testing.T, fixture *bootstrapProofFixture) {
			if err := os.Remove(fixture.plan.Authority.Installation.CurrentReleaseLink); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("unrelated", fixture.plan.Authority.Installation.CurrentReleaseLink); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "untrusted tree", adjust: func(_ *testing.T, fixture *bootstrapProofFixture) { fixture.config.publisher.trustKeys = nil }},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newBootstrapProofFixture(t)
			test.adjust(t, &fixture)
			calls := 0
			result, err := provisionBootstrapProofWithConfig(context.Background(), fixture.plan, fixture.operationID, issueFixtureBootstrapProof(t, &calls), fixture.config)
			if !errors.Is(err, ErrConflict) || result != (BootstrapProofResult{}) || calls != 0 {
				t.Fatalf("preflight = %#v, %v, calls=%d", result, err, calls)
			}
			if _, statErr := os.Lstat(fixture.proofPath()); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("preflight made final artifact: %v", statErr)
			}
			if _, statErr := os.Lstat(fixture.temporaryPath()); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("preflight made temporary artifact: %v", statErr)
			}
		})
	}
}

func TestProvisionBootstrapProofResumesOnlyExactPublishedTemporary(t *testing.T) {
	fixture := newBootstrapProofFixture(t)
	if err := os.WriteFile(fixture.temporaryPath(), []byte(bootstrapProofFixtureToken), bootstrapProofMode); err != nil {
		t.Fatal(err)
	}
	calls := 0
	result, err := provisionBootstrapProofWithConfig(context.Background(), fixture.plan, fixture.operationID, issueFixtureBootstrapProof(t, &calls), fixture.config)
	if err != nil || result != (BootstrapProofResult{Status: BootstrapProofStatusCreated}) || calls != 0 {
		t.Fatalf("published temp resume = %#v, %v, calls=%d", result, err, calls)
	}
	assertBootstrapProofArtifact(t, fixture.proofPath(), fixture.config.publisher.root, bootstrapProofFixtureToken)

	fixture = newBootstrapProofFixture(t)
	if err := os.WriteFile(fixture.temporaryPath(), []byte("partial"), bootstrapProofMode); err != nil {
		t.Fatal(err)
	}
	calls = 0
	result, err = provisionBootstrapProofWithConfig(context.Background(), fixture.plan, fixture.operationID, issueFixtureBootstrapProof(t, &calls), fixture.config)
	if !errors.Is(err, ErrBootstrapPending) || result.Status != BootstrapProofStatusPendingRecovery || calls != 0 {
		t.Fatalf("partial temp recovery = %#v, %v, calls=%d", result, err, calls)
	}
	if _, err := os.Lstat(fixture.temporaryPath()); err != nil {
		t.Fatalf("partial temp was removed: %v", err)
	}
}

func TestProvisionBootstrapProofRecoveredTemporaryRequiresRootFsyncBeforePublish(t *testing.T) {
	fixture := newBootstrapProofFixture(t)
	if err := os.WriteFile(fixture.temporaryPath(), []byte(bootstrapProofFixtureToken), bootstrapProofMode); err != nil {
		t.Fatal(err)
	}
	originalSync := fixture.config.publisher.syncFile
	syncCalls := 0
	fixture.config.publisher.syncFile = func(fd int) error {
		link, _ := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
		if link == fixture.temporaryPath() {
			syncCalls++
			return unix.EIO // models child death after a complete write but before fd5 fsync.
		}
		return originalSync(fd)
	}
	calls := 0
	result, err := provisionBootstrapProofWithConfig(context.Background(), fixture.plan, fixture.operationID, issueFixtureBootstrapProof(t, &calls), fixture.config)
	if !errors.Is(err, ErrBootstrapPending) || result.Status != BootstrapProofStatusPendingRecovery || calls != 0 || syncCalls != 1 {
		t.Fatalf("unfsynced complete temp = %#v, %v, issue=%d sync=%d", result, err, calls, syncCalls)
	}
	if _, statErr := os.Lstat(fixture.proofPath()); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("unfsynced temp was published: %v", statErr)
	}
	assertBootstrapProofArtifact(t, fixture.temporaryPath(), fixture.config.publisher.root, bootstrapProofFixtureToken)
}

func TestProvisionBootstrapProofExistingArtifactsRequireLedgerVerification(t *testing.T) {
	for _, test := range []struct {
		name       string
		prepare    func(t *testing.T, fixture bootstrapProofFixture)
		status     BootstrapProofVerificationStatus
		verifyErr  error
		wantStatus BootstrapProofStatus
		wantErr    error
		wantFinal  bool
	}{
		{name: "final closed after admin", prepare: func(t *testing.T, fixture bootstrapProofFixture) {
			if err := os.WriteFile(fixture.proofPath(), []byte(bootstrapProofFixtureToken), bootstrapProofMode); err != nil {
				t.Fatal(err)
			}
		}, status: BootstrapProofVerificationStatusClosed, wantStatus: BootstrapProofStatusClosed, wantFinal: true},
		{name: "final stale pending", prepare: func(t *testing.T, fixture bootstrapProofFixture) {
			if err := os.WriteFile(fixture.proofPath(), []byte(bootstrapProofFixtureToken), bootstrapProofMode); err != nil {
				t.Fatal(err)
			}
		}, status: BootstrapProofVerificationStatusPending, wantStatus: BootstrapProofStatusPendingRecovery, wantErr: ErrBootstrapPending, wantFinal: true},
		{name: "complete temp stale pending", prepare: func(t *testing.T, fixture bootstrapProofFixture) {
			if err := os.WriteFile(fixture.temporaryPath(), []byte(bootstrapProofFixtureToken), bootstrapProofMode); err != nil {
				t.Fatal(err)
			}
		}, status: BootstrapProofVerificationStatusPending, wantStatus: BootstrapProofStatusPendingRecovery, wantErr: ErrBootstrapPending},
		{name: "final ledger unavailable", prepare: func(t *testing.T, fixture bootstrapProofFixture) {
			if err := os.WriteFile(fixture.proofPath(), []byte(bootstrapProofFixtureToken), bootstrapProofMode); err != nil {
				t.Fatal(err)
			}
		}, verifyErr: errors.New("private database failure"), wantStatus: BootstrapProofStatusPendingRecovery, wantErr: ErrBootstrapPending, wantFinal: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newBootstrapProofFixture(t)
			test.prepare(t, fixture)
			issues := 0
			verifications := 0
			issuer := bootstrapProofIssuerWithVerification{
				issue: bootstrapProofIssuerFunc(func(context.Context, setup.InstallationDocument, *os.File, *os.File) (BootstrapProofIssueResult, error) {
					issues++
					return BootstrapProofIssueResult{}, errors.New("must not reissue existing evidence")
				}),
				verify: func(_ context.Context, _ setup.InstallationDocument, _ *os.File, proof *os.File) (BootstrapProofVerificationResult, error) {
					verifications++
					if proof == nil {
						t.Fatal("ledger verifier did not receive protected descriptor")
					}
					return BootstrapProofVerificationResult{Status: test.status}, test.verifyErr
				},
			}
			result, err := provisionBootstrapProofWithConfig(context.Background(), fixture.plan, fixture.operationID, issuer, fixture.config)
			if !errors.Is(err, test.wantErr) || result.Status != test.wantStatus || issues != 0 || verifications == 0 {
				t.Fatalf("existing artifact result=%#v err=%v issue=%d verify=%d", result, err, issues, verifications)
			}
			if test.wantFinal {
				assertBootstrapProofArtifact(t, fixture.proofPath(), fixture.config.publisher.root, bootstrapProofFixtureToken)
			}
			if test.status == BootstrapProofVerificationStatusPending {
				path := fixture.temporaryPath()
				if test.wantFinal {
					path = fixture.proofPath()
				}
				if _, statErr := os.Lstat(path); statErr != nil {
					t.Fatalf("pending evidence was removed: %v", statErr)
				}
			}
		})
	}
}

func TestProvisionBootstrapProofFreshIssueRequiresLedgerRevalidation(t *testing.T) {
	fixture := newBootstrapProofFixture(t)
	issues := 0
	verifications := 0
	issuer := bootstrapProofIssuerWithVerification{
		issue: bootstrapProofIssuerFunc(func(_ context.Context, _ setup.InstallationDocument, _ *os.File, sink *os.File) (BootstrapProofIssueResult, error) {
			issues++
			if _, err := sink.Write([]byte(bootstrapProofFixtureToken)); err != nil {
				t.Fatal(err)
			}
			return BootstrapProofIssueResult{Status: BootstrapProofIssueStatusIssued}, nil
		}),
		verify: func(context.Context, setup.InstallationDocument, *os.File, *os.File) (BootstrapProofVerificationResult, error) {
			verifications++
			return BootstrapProofVerificationResult{Status: BootstrapProofVerificationStatusPending}, nil
		},
	}
	result, err := provisionBootstrapProofWithConfig(context.Background(), fixture.plan, fixture.operationID, issuer, fixture.config)
	if !errors.Is(err, ErrBootstrapPending) || result.Status != BootstrapProofStatusPendingRecovery || issues != 1 || verifications != 1 {
		t.Fatalf("fresh verification result=%#v err=%v issue=%d verify=%d", result, err, issues, verifications)
	}
	if _, statErr := os.Lstat(fixture.proofPath()); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("unusable fresh proof was published: %v", statErr)
	}
	assertBootstrapProofArtifact(t, fixture.temporaryPath(), fixture.config.publisher.root, bootstrapProofFixtureToken)
}

func TestProvisionBootstrapProofConservativelyPreservesAmbiguousIssuerFailure(t *testing.T) {
	fixture := newBootstrapProofFixture(t)
	calls := 0
	issuer := bootstrapProofIssuerFunc(func(context.Context, setup.InstallationDocument, *os.File, *os.File) (BootstrapProofIssueResult, error) {
		calls++
		return BootstrapProofIssueResult{}, errors.New("private child or database failure")
	})
	result, err := provisionBootstrapProofWithConfig(context.Background(), fixture.plan, fixture.operationID, issuer, fixture.config)
	if !errors.Is(err, ErrBootstrapPending) || result.Status != BootstrapProofStatusPendingRecovery || calls != 1 {
		t.Fatalf("ambiguous failure = %#v, %v, calls=%d", result, err, calls)
	}
	info, statErr := os.Lstat(fixture.temporaryPath())
	if statErr != nil || !info.Mode().IsRegular() || info.Size() != 0 {
		t.Fatalf("ambiguous sink not retained as exact empty file: %#v, %v", info, statErr)
	}
}

func TestProvisionBootstrapProofClosedAndPendingResultsOnlyRemoveEmptyKnownSink(t *testing.T) {
	for _, test := range []struct {
		name       string
		status     BootstrapProofIssueStatus
		wantStatus BootstrapProofStatus
		wantErr    error
	}{
		{name: "closed", status: BootstrapProofIssueStatusClosed, wantStatus: BootstrapProofStatusClosed},
		{name: "pending", status: BootstrapProofIssueStatusPending, wantStatus: BootstrapProofStatusPendingRecovery, wantErr: ErrBootstrapPending},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newBootstrapProofFixture(t)
			result, err := provisionBootstrapProofWithConfig(context.Background(), fixture.plan, fixture.operationID,
				bootstrapProofIssuerFunc(func(context.Context, setup.InstallationDocument, *os.File, *os.File) (BootstrapProofIssueResult, error) {
					return BootstrapProofIssueResult{Status: test.status}, nil
				}), fixture.config)
			if !errors.Is(err, test.wantErr) || result.Status != test.wantStatus {
				t.Fatalf("closed status = %#v, %v", result, err)
			}
			if _, statErr := os.Lstat(fixture.temporaryPath()); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("empty known sink remains: %v", statErr)
			}
		})
	}
}

func TestProvisionBootstrapProofRejectsUnsafeExistingArtifactsWithoutIssue(t *testing.T) {
	for _, test := range []struct {
		name  string
		place func(t *testing.T, fixture bootstrapProofFixture)
	}{
		{name: "final symlink", place: func(t *testing.T, fixture bootstrapProofFixture) {
			if err := os.Symlink("outside", fixture.proofPath()); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "final fifo", place: func(t *testing.T, fixture bootstrapProofFixture) {
			if err := unix.Mkfifo(fixture.proofPath(), bootstrapProofMode); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "final wrong mode", place: func(t *testing.T, fixture bootstrapProofFixture) {
			if err := os.WriteFile(fixture.proofPath(), []byte(bootstrapProofFixtureToken), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "temporary fifo", place: func(t *testing.T, fixture bootstrapProofFixture) {
			if err := unix.Mkfifo(fixture.temporaryPath(), bootstrapProofMode); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newBootstrapProofFixture(t)
			test.place(t, fixture)
			calls := 0
			_, err := provisionBootstrapProofWithConfig(context.Background(), fixture.plan, fixture.operationID, issueFixtureBootstrapProof(t, &calls), fixture.config)
			if !errors.Is(err, ErrConflict) || calls != 0 {
				t.Fatalf("unsafe artifact error=%v calls=%d", err, calls)
			}
		})
	}
}

func TestProvisionBootstrapProofRetainsLockDuringIssueAndResumesDirectorySyncAmbiguity(t *testing.T) {
	fixture := newBootstrapProofFixture(t)
	originalSync := fixture.config.publisher.syncDirectory
	failed := false
	fixture.config.publisher.syncDirectory = func(fd int) error {
		link, _ := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
		if link == fixture.plan.Authority.Installation.RecoveryDirectory && !failed {
			// The first recovery-directory sync persists the empty sink. The next
			// one is the post-rename durability acknowledgement.
			failed = true
			return originalSync(fd)
		}
		if link == fixture.plan.Authority.Installation.RecoveryDirectory && failed {
			return unix.EIO
		}
		return originalSync(fd)
	}
	calls := 0
	issuer := bootstrapProofIssuerFunc(func(ctx context.Context, _ setup.InstallationDocument, _ *os.File, sink *os.File) (BootstrapProofIssueResult, error) {
		calls++
		lock, err := unix.Open(fixture.config.publisher.lockPath, unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer unix.Close(lock) //nolint:errcheck
		if err := unix.Flock(lock, unix.LOCK_EX|unix.LOCK_NB); !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
			t.Fatalf("setup lock was not held during issue: %v", err)
		}
		if _, err := sink.Write([]byte(bootstrapProofFixtureToken)); err != nil || ctx.Err() != nil {
			t.Fatalf("write proof: %v", err)
		}
		return BootstrapProofIssueResult{Status: BootstrapProofIssueStatusIssued}, nil
	})
	_, err := provisionBootstrapProofWithConfig(context.Background(), fixture.plan, fixture.operationID, issuer, fixture.config)
	if !errors.Is(err, ErrUnavailable) || calls != 1 {
		t.Fatalf("directory-sync ambiguity = %v calls=%d", err, calls)
	}
	assertBootstrapProofArtifact(t, fixture.proofPath(), fixture.config.publisher.root, bootstrapProofFixtureToken)
	fixture.config.publisher.syncDirectory = originalSync
	result, err := provisionBootstrapProofWithConfig(context.Background(), fixture.plan, fixture.operationID, issueFixtureBootstrapProof(t, &calls), fixture.config)
	if err != nil || result.Status != BootstrapProofStatusUnchanged || calls != 1 {
		t.Fatalf("directory-sync resume = %#v, %v calls=%d", result, err, calls)
	}
}

func TestProvisionBootstrapProofRejectsCancellationAndRenameConflict(t *testing.T) {
	fixture := newBootstrapProofFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := provisionBootstrapProofWithConfig(ctx, fixture.plan, fixture.operationID, issueFixtureBootstrapProof(t, new(int)), fixture.config); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("cancelled provision = %v", err)
	}
	if _, err := os.Lstat(fixture.proofPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cancelled provision mutated artifact: %v", err)
	}

	fixture = newBootstrapProofFixture(t)
	fixture.config.publisher.renameNoReplace = func(int, string, int, string) error { return unix.EEXIST }
	calls := 0
	if _, err := provisionBootstrapProofWithConfig(context.Background(), fixture.plan, fixture.operationID, issueFixtureBootstrapProof(t, &calls), fixture.config); !errors.Is(err, ErrConflict) || calls != 1 {
		t.Fatalf("rename conflict error=%v calls=%d", err, calls)
	}
	if _, err := os.Lstat(fixture.temporaryPath()); err != nil {
		t.Fatalf("post-issue temp must remain after rename conflict: %v", err)
	}
}

func TestProvisionBootstrapProofResyncsExactNoReplaceRaceWithoutReissue(t *testing.T) {
	fixture := newBootstrapProofFixture(t)
	fixture.config.publisher.renameNoReplace = func(parent int, temporary string, destinationParent int, final string) error {
		if err := unix.Linkat(parent, temporary, destinationParent, final, 0); err != nil {
			t.Fatal(err)
		}
		return unix.EEXIST
	}
	calls := 0
	result, err := provisionBootstrapProofWithConfig(context.Background(), fixture.plan, fixture.operationID, issueFixtureBootstrapProof(t, &calls), fixture.config)
	if err != nil || result.Status != BootstrapProofStatusCreated || calls != 1 {
		t.Fatalf("exact no-replace race = %#v, %v, calls=%d", result, err, calls)
	}
	assertBootstrapProofArtifact(t, fixture.proofPath(), fixture.config.publisher.root, bootstrapProofFixtureToken)
	if _, err := os.Lstat(fixture.temporaryPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("exact race left temporary proof: %v", err)
	}
}

func TestProvisionBootstrapProofCleansOnlyFreshSinkAfterPreIssueSyncFailure(t *testing.T) {
	fixture := newBootstrapProofFixture(t)
	fixture.config.publisher.syncFile = func(int) error { return unix.EIO }
	calls := 0
	if _, err := provisionBootstrapProofWithConfig(context.Background(), fixture.plan, fixture.operationID, issueFixtureBootstrapProof(t, &calls), fixture.config); !errors.Is(err, ErrUnavailable) || calls != 0 {
		t.Fatalf("pre-issue sync failure error=%v calls=%d", err, calls)
	}
	if _, err := os.Lstat(fixture.temporaryPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fresh pre-issue sink remains: %v", err)
	}
}

func assertBootstrapProofArtifact(t *testing.T, path string, expected owner, token string) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != bootstrapProofMode || info.Size() != bootstrapProofLength {
		t.Fatalf("proof artifact metadata = %#v, %v", info, err)
	}
	var stat unix.Stat_t
	if err := unix.Lstat(path, &stat); err != nil || int(stat.Uid) != expected.uid || int(stat.Gid) != expected.gid {
		t.Fatalf("proof artifact ownership = %#v, %v", stat, err)
	}
	contents, err := os.ReadFile(path)
	if err != nil || string(contents) != token || strings.Contains(string(contents), "\n") {
		t.Fatalf("proof artifact contents invalid: %v", err)
	}
}
