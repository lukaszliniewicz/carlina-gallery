package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupapply"
)

const setupBootstrapIssueTestProof = "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"

type setupBootstrapIssueRepositoryFunc func(context.Context, string) (identity.IssuedBootstrapProof, error)

func (function setupBootstrapIssueRepositoryFunc) IssueBootstrapProof(ctx context.Context, requestID string) (identity.IssuedBootstrapProof, error) {
	return function(ctx, requestID)
}

func (function setupBootstrapIssueRepositoryFunc) RotateBootstrapProof(ctx context.Context, requestID string) (identity.IssuedBootstrapProof, error) {
	return function(ctx, requestID)
}

func (function setupBootstrapIssueRepositoryFunc) VerifyBootstrapProof(context.Context, string) (identity.BootstrapProofVerification, error) {
	return identity.BootstrapProofVerification{State: identity.BootstrapProofVerificationUsable}, nil
}

func TestInitializeSetupBootstrapIssueOrdersProtectedChecksBeforeIssue(t *testing.T) {
	var calls []string
	dependencies := testSetupBootstrapIssueDependencies(t, &calls)
	var wrote []byte
	dependencies.writeAndSyncProof = func(fd int, proof []byte) error {
		calls = append(calls, "write")
		if fd != 9 || !bytes.Equal(proof, []byte(setupBootstrapIssueTestProof)) {
			t.Fatal("proof write escaped the fixed sink")
		}
		wrote = append([]byte(nil), proof...)
		return nil
	}
	document := testSetupBootstrapIssueDocument(t)
	dto, err := initializeSetupBootstrapIssueWithDependencies(context.Background(), document, 9, dependencies)
	if err != nil || dto != (setupBootstrapIssueDTO{Version: setupBootstrapIssueVersion, Status: "issued"}) {
		t.Fatalf("initialize bootstrap issue = %#v, %v", dto, err)
	}
	if got, want := strings.Join(calls, ","), "open,topology,current,credential,repository,issue,write,close"; got != want {
		t.Fatalf("call order = %q, want %q", got, want)
	}
	if !bytes.Equal(wrote, []byte(setupBootstrapIssueTestProof)) {
		t.Fatal("proof was not sent only to sink writer")
	}
}

func TestInitializeSetupBootstrapRotateUsesOnlyRotationRepositoryAction(t *testing.T) {
	var calls []string
	dependencies := testSetupBootstrapIssueDependencies(t, &calls)
	dependencies.issue = func(context.Context, setupBootstrapIssueRepository, string) (identity.IssuedBootstrapProof, error) {
		t.Fatal("rotation called initial issue action")
		return identity.IssuedBootstrapProof{}, nil
	}
	dependencies.rotate = func(_ context.Context, _ setupBootstrapIssueRepository, requestID string) (identity.IssuedBootstrapProof, error) {
		calls = append(calls, "rotate")
		if !strings.HasPrefix(requestID, "bootstrap-rotate-") || len(requestID) != len("bootstrap-rotate-")+64 {
			t.Fatal("rotation request ID was not locally derived")
		}
		return identity.IssuedBootstrapProof{Proof: setupBootstrapIssueTestProof}, nil
	}
	dto, err := initializeSetupBootstrapRotateWithDependencies(context.Background(), testSetupBootstrapIssueDocument(t), 9, dependencies)
	if err != nil || dto != (setupBootstrapIssueDTO{Version: setupBootstrapIssueVersion, Status: "issued"}) {
		t.Fatalf("initialize bootstrap rotation = %#v, %v", dto, err)
	}
	if got, want := strings.Join(calls, ","), "open,topology,current,credential,repository,rotate,write,close"; got != want {
		t.Fatalf("call order = %q, want %q", got, want)
	}
	if err := runSetup([]string{"bootstrap-rotate", "private"}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil || err.Error() != "setup bootstrap-issue accepts no arguments" {
		t.Fatalf("hidden rotate argument error = %v", err)
	}
}

func TestInitializeSetupBootstrapIssueStopsBeforeIssueAndRedacts(t *testing.T) {
	for _, test := range []struct {
		name   string
		adjust func(*setupBootstrapIssueDependencies, *[]string)
		want   string
	}{
		{name: "open", adjust: func(dependencies *setupBootstrapIssueDependencies, calls *[]string) {
			dependencies.openPool = func(context.Context) (*pgxpool.Pool, error) {
				*calls = append(*calls, "open")
				return nil, errors.New("private database failure")
			}
		}, want: "open"},
		{name: "topology", adjust: func(dependencies *setupBootstrapIssueDependencies, calls *[]string) {
			dependencies.topology = func(context.Context, *pgxpool.Pool) database.SetupTopologyReport {
				*calls = append(*calls, "topology")
				return database.SetupTopologyReport{Status: database.SetupTopologyStatusFail}
			}
		}, want: "open,topology,close"},
		{name: "schema", adjust: func(dependencies *setupBootstrapIssueDependencies, calls *[]string) {
			dependencies.requireCurrent = func(context.Context, *pgxpool.Pool) error {
				*calls = append(*calls, "current")
				return errors.New("private schema failure")
			}
		}, want: "open,topology,current,close"},
		{name: "credential", adjust: func(dependencies *setupBootstrapIssueDependencies, calls *[]string) {
			dependencies.credentialReady = func(context.Context, *pgxpool.Pool, string) error {
				*calls = append(*calls, "credential")
				return errors.New("key=/secret")
			}
		}, want: "open,topology,current,credential,close"},
		{name: "repository", adjust: func(dependencies *setupBootstrapIssueDependencies, calls *[]string) {
			dependencies.newRepository = func(*pgxpool.Pool) (setupBootstrapIssueRepository, error) {
				*calls = append(*calls, "repository")
				return nil, errors.New("private repository failure")
			}
		}, want: "open,topology,current,credential,repository,close"},
		{name: "issue", adjust: func(dependencies *setupBootstrapIssueDependencies, calls *[]string) {
			dependencies.issue = func(context.Context, setupBootstrapIssueRepository, string) (identity.IssuedBootstrapProof, error) {
				*calls = append(*calls, "issue")
				return identity.IssuedBootstrapProof{}, errors.New("private issue failure")
			}
		}, want: "open,topology,current,credential,repository,issue,close"},
		{name: "proof write", adjust: func(dependencies *setupBootstrapIssueDependencies, calls *[]string) {
			dependencies.writeAndSyncProof = func(int, []byte) error {
				*calls = append(*calls, "write")
				return errors.New("proof=private")
			}
		}, want: "open,topology,current,credential,repository,issue,write,close"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls []string
			dependencies := testSetupBootstrapIssueDependencies(t, &calls)
			test.adjust(&dependencies, &calls)
			dto, err := initializeSetupBootstrapIssueWithDependencies(context.Background(), testSetupBootstrapIssueDocument(t), 9, dependencies)
			if !errors.Is(err, errSetupBootstrapIssueUnavailable) || dto != (setupBootstrapIssueDTO{}) {
				t.Fatalf("initialize error=%v dto=%#v", err, dto)
			}
			if strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "/secret") || strings.Contains(err.Error(), "proof=") {
				t.Fatalf("error disclosed protected failure: %v", err)
			}
			if got := strings.Join(calls, ","); got != test.want {
				t.Fatalf("call order=%q want=%q", got, test.want)
			}
		})
	}
}

func TestInitializeSetupBootstrapIssueMapsTerminalRepositoryStatesWithoutWriting(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		want string
	}{
		{name: "admin", err: identity.ErrAlreadyBootstrapped, want: "closed"},
		{name: "pending", err: identity.ErrBootstrapPending, want: "pending"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls []string
			dependencies := testSetupBootstrapIssueDependencies(t, &calls)
			dependencies.issue = func(context.Context, setupBootstrapIssueRepository, string) (identity.IssuedBootstrapProof, error) {
				calls = append(calls, "issue")
				return identity.IssuedBootstrapProof{}, test.err
			}
			dto, err := initializeSetupBootstrapIssueWithDependencies(context.Background(), testSetupBootstrapIssueDocument(t), 9, dependencies)
			if err != nil || dto != (setupBootstrapIssueDTO{Version: setupBootstrapIssueVersion, Status: test.want}) {
				t.Fatalf("terminal state = %#v, %v", dto, err)
			}
			if strings.Contains(strings.Join(calls, ","), "write") {
				t.Fatal("terminal repository result wrote a proof")
			}
		})
	}
}

func TestInitializeSetupBootstrapVerifyOrdersProtectedChecksAndMapsClosedStates(t *testing.T) {
	for _, test := range []struct {
		name  string
		state identity.BootstrapProofVerificationState
		want  string
	}{
		{name: "usable", state: identity.BootstrapProofVerificationUsable, want: "usable"},
		{name: "pending", state: identity.BootstrapProofVerificationPending, want: "pending"},
		{name: "closed", state: identity.BootstrapProofVerificationClosed, want: "closed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls []string
			dependencies := testSetupBootstrapIssueDependencies(t, &calls)
			dependencies.verify = func(context.Context, setupBootstrapIssueRepository, string) (identity.BootstrapProofVerification, error) {
				calls = append(calls, "verify")
				return identity.BootstrapProofVerification{State: test.state}, nil
			}
			dto, err := initializeSetupBootstrapVerifyWithDependencies(context.Background(), testSetupBootstrapIssueDocument(t), 9, dependencies)
			if err != nil || dto != (setupBootstrapVerifyDTO{Version: setupBootstrapIssueVersion, Status: test.want}) {
				t.Fatalf("initialize bootstrap verify = %#v, %v", dto, err)
			}
			if got, want := strings.Join(calls, ","), "read,open,topology,current,credential,repository,verify,close"; got != want {
				t.Fatalf("call order = %q, want %q", got, want)
			}
		})
	}
}

func TestInitializeSetupBootstrapVerifyStopsAndRedacts(t *testing.T) {
	for _, test := range []struct {
		name   string
		adjust func(*setupBootstrapIssueDependencies, *[]string)
		want   string
	}{
		{name: "proof", adjust: func(dependencies *setupBootstrapIssueDependencies, calls *[]string) {
			dependencies.readProof = func(int) ([]byte, error) { *calls = append(*calls, "read"); return nil, errors.New("proof=private") }
		}, want: "read"},
		{name: "database", adjust: func(dependencies *setupBootstrapIssueDependencies, calls *[]string) {
			dependencies.openPool = func(context.Context) (*pgxpool.Pool, error) {
				*calls = append(*calls, "open")
				return nil, errors.New("database=private")
			}
		}, want: "read,open"},
		{name: "verify", adjust: func(dependencies *setupBootstrapIssueDependencies, calls *[]string) {
			dependencies.verify = func(context.Context, setupBootstrapIssueRepository, string) (identity.BootstrapProofVerification, error) {
				*calls = append(*calls, "verify")
				return identity.BootstrapProofVerification{}, errors.New("proof=private")
			}
		}, want: "read,open,topology,current,credential,repository,verify,close"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls []string
			dependencies := testSetupBootstrapIssueDependencies(t, &calls)
			test.adjust(&dependencies, &calls)
			dto, err := initializeSetupBootstrapVerifyWithDependencies(context.Background(), testSetupBootstrapIssueDocument(t), 9, dependencies)
			if !errors.Is(err, errSetupBootstrapIssueUnavailable) || dto != (setupBootstrapVerifyDTO{}) || strings.Contains(err.Error(), "private") {
				t.Fatalf("verify error=%v dto=%#v", err, dto)
			}
			if got := strings.Join(calls, ","); got != test.want {
				t.Fatalf("call order=%q want=%q", got, test.want)
			}
		})
	}
}

func TestRunSetupBootstrapIssueRejectsBeforeDatabaseAndWritesClosedDTO(t *testing.T) {
	if err := runSetup([]string{"bootstrap-issue", "private"}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil || err.Error() != "setup bootstrap-issue accepts no arguments" {
		t.Fatalf("dispatch argument error = %v", err)
	}
	if err := runSetupBootstrapIssueWithDependencies([]string{"private"}, &bytes.Buffer{}, func() bool { return true }, nil, nil, nil, nil); err == nil || err.Error() != "setup bootstrap-issue accepts no arguments" {
		t.Fatalf("argument error = %v", err)
	}
	document := testSetupBootstrapIssueDocument(t)
	for _, test := range []struct {
		name       string
		identity   func() bool
		authority  func() (setup.InstallationDocument, bool)
		candidate  func() bool
		sink       func() (int, bool)
		wantCalled bool
	}{
		{name: "identity", identity: func() bool { return false }, authority: func() (setup.InstallationDocument, bool) { return document, true }, candidate: func() bool { return true }, sink: func() (int, bool) { return 9, true }},
		{name: "authority", identity: func() bool { return true }, authority: func() (setup.InstallationDocument, bool) { return setup.InstallationDocument{}, false }, candidate: func() bool { return true }, sink: func() (int, bool) { return 9, true }},
		{name: "candidate", identity: func() bool { return true }, authority: func() (setup.InstallationDocument, bool) { return document, true }, candidate: func() bool { return false }, sink: func() (int, bool) { return 9, true }},
		{name: "sink", identity: func() bool { return true }, authority: func() (setup.InstallationDocument, bool) { return document, true }, candidate: func() bool { return true }, sink: func() (int, bool) { return -1, false }},
	} {
		t.Run(test.name, func(t *testing.T) {
			called := false
			err := runSetupBootstrapIssueWithDependencies(nil, &bytes.Buffer{}, test.identity, test.authority, test.candidate, test.sink,
				func(context.Context, setup.InstallationDocument, int) (setupBootstrapIssueDTO, error) {
					called = true
					return setupBootstrapIssueDTO{Version: 1, Status: "issued"}, nil
				})
			if !errors.Is(err, errSetupBootstrapIssueUnavailable) || called != test.wantCalled {
				t.Fatalf("preflight error=%v database=%v", err, called)
			}
		})
	}
	var stdout bytes.Buffer
	err := runSetupBootstrapIssueWithDependencies(nil, &stdout, func() bool { return true }, func() (setup.InstallationDocument, bool) { return document, true }, func() bool { return true }, func() (int, bool) { return 9, true },
		func(context.Context, setup.InstallationDocument, int) (setupBootstrapIssueDTO, error) {
			return setupBootstrapIssueDTO{Version: 1, Status: "issued"}, nil
		})
	if err != nil || stdout.String() != "{\"version\":1,\"status\":\"issued\"}\n" {
		t.Fatalf("closed child dto = %q, %v", stdout.String(), err)
	}
}

func TestRunSetupBootstrapVerifyRejectsBeforeDatabaseAndWritesClosedDTO(t *testing.T) {
	if err := runSetup([]string{"bootstrap-verify", "private"}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil || err.Error() != "setup bootstrap-verify accepts no arguments" {
		t.Fatalf("dispatch argument error = %v", err)
	}
	document := testSetupBootstrapIssueDocument(t)
	called := false
	err := runSetupBootstrapVerifyWithDependencies(nil, &bytes.Buffer{}, func() bool { return false }, func() (setup.InstallationDocument, bool) { return document, true }, func() bool { return true }, func() (int, bool) { return 9, true },
		func(context.Context, setup.InstallationDocument, int) (setupBootstrapVerifyDTO, error) {
			called = true
			return setupBootstrapVerifyDTO{Version: 1, Status: "usable"}, nil
		})
	if !errors.Is(err, errSetupBootstrapIssueUnavailable) || called {
		t.Fatalf("verify identity preflight error=%v called=%v", err, called)
	}
	var stdout bytes.Buffer
	err = runSetupBootstrapVerifyWithDependencies(nil, &stdout, func() bool { return true }, func() (setup.InstallationDocument, bool) { return document, true }, func() bool { return true }, func() (int, bool) { return 9, true },
		func(context.Context, setup.InstallationDocument, int) (setupBootstrapVerifyDTO, error) {
			return setupBootstrapVerifyDTO{Version: 1, Status: "pending"}, nil
		})
	if err != nil || stdout.String() != "{\"version\":1,\"status\":\"pending\"}\n" {
		t.Fatalf("closed verify dto = %q, %v", stdout.String(), err)
	}
}

func TestSetupBootstrapIssueDTOAndProofValidationAreStrict(t *testing.T) {
	dto, ok := decodeSetupBootstrapIssueDTO([]byte(`{"version":1,"status":"issued"}`))
	if !ok || dto.Status != "issued" {
		t.Fatalf("decode valid dto = %#v %v", dto, ok)
	}
	for _, value := range [][]byte{
		[]byte(`{"version":1,"status":"issued","private":"x"}`),
		[]byte(`{"version":1,"status":"other"}`),
		[]byte(`{"version":1,"version":1,"status":"issued"}`),
		[]byte(`{"version":1,"status":"issued"}{}`),
	} {
		if _, ok := decodeSetupBootstrapIssueDTO(value); ok {
			t.Fatalf("accepted invalid dto %q", value)
		}
	}
	if dto, ok := decodeSetupBootstrapVerifyDTO([]byte(`{"version":1,"status":"usable"}`)); !ok || dto.Status != "usable" {
		t.Fatalf("decode valid verify dto = %#v %v", dto, ok)
	}
	for _, value := range [][]byte{
		[]byte(`{"version":1,"status":"issued"}`),
		[]byte(`{"version":1,"status":"usable","private":"x"}`),
		[]byte(`{"version":1,"status":"usable"}{}`),
	} {
		if _, ok := decodeSetupBootstrapVerifyDTO(value); ok {
			t.Fatalf("accepted invalid verify dto %q", value)
		}
	}
	if !validSetupBootstrapIssueProof([]byte(setupBootstrapIssueTestProof)) {
		t.Fatal("valid synthetic proof rejected")
	}
	for _, proof := range [][]byte{nil, []byte("bad\n"), []byte(strings.Repeat("A", 42)), []byte(strings.Repeat("A", 44))} {
		if validSetupBootstrapIssueProof(proof) {
			t.Fatalf("accepted invalid proof shape %q", proof)
		}
	}
}

func testSetupBootstrapIssueDocument(t *testing.T) setup.InstallationDocument {
	t.Helper()
	plan, err := setupapply.BuildInitialPlan(setupapply.InitialOptions{
		PublicOrigin: "https://gallery.example.test", ReleaseTrustKeyID: "release-test", ActiveKeyID: "active.key-1", AllowedNextcloudOrigins: []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	return plan.Authority.Installation
}

func testSetupBootstrapIssueDependencies(t *testing.T, calls *[]string) setupBootstrapIssueDependencies {
	t.Helper()
	appendCall := func(value string) {
		if calls != nil {
			*calls = append(*calls, value)
		}
	}
	return setupBootstrapIssueDependencies{
		openPool:  func(context.Context) (*pgxpool.Pool, error) { appendCall("open"); return new(pgxpool.Pool), nil },
		closePool: func(*pgxpool.Pool) { appendCall("close") },
		topology: func(context.Context, *pgxpool.Pool) database.SetupTopologyReport {
			appendCall("topology")
			return database.SetupTopologyReport{Status: database.SetupTopologyStatusPass}
		},
		requireCurrent: func(context.Context, *pgxpool.Pool) error { appendCall("current"); return nil },
		credentialReady: func(context.Context, *pgxpool.Pool, string) error {
			appendCall("credential")
			return nil
		},
		newRepository: func(*pgxpool.Pool) (setupBootstrapIssueRepository, error) {
			appendCall("repository")
			return setupBootstrapIssueRepositoryFunc(func(context.Context, string) (identity.IssuedBootstrapProof, error) {
				return identity.IssuedBootstrapProof{Proof: setupBootstrapIssueTestProof}, nil
			}), nil
		},
		issue: func(ctx context.Context, repository setupBootstrapIssueRepository, requestID string) (identity.IssuedBootstrapProof, error) {
			appendCall("issue")
			if !strings.HasPrefix(requestID, "bootstrap-proof-") || len(requestID) != len("bootstrap-proof-")+64 {
				t.Fatal("request ID was not locally derived and bounded")
			}
			return repository.IssueBootstrapProof(ctx, requestID)
		},
		rotate: func(ctx context.Context, repository setupBootstrapIssueRepository, requestID string) (identity.IssuedBootstrapProof, error) {
			appendCall("rotate")
			return repository.RotateBootstrapProof(ctx, requestID)
		},
		verify: func(ctx context.Context, repository setupBootstrapIssueRepository, proof string) (identity.BootstrapProofVerification, error) {
			appendCall("verify")
			return repository.VerifyBootstrapProof(ctx, proof)
		},
		readProof: func(_ int) ([]byte, error) {
			appendCall("read")
			return []byte(setupBootstrapIssueTestProof), nil
		},
		writeAndSyncProof: func(_ int, proof []byte) error {
			appendCall("write")
			if !validSetupBootstrapIssueProof(proof) {
				t.Fatal("writer received invalid proof")
			}
			return nil
		},
	}
}
