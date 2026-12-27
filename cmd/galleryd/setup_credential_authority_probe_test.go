package main

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialkeys"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupapply"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupcheck"
)

type setupCredentialAuthorityProbeServiceFunc func(context.Context) (credentialkeys.Status, error)

func (function setupCredentialAuthorityProbeServiceFunc) Status(ctx context.Context) (credentialkeys.Status, error) {
	return function(ctx)
}

func TestInspectSetupCredentialAuthorityProjectsOnlyReadOnlyStatus(t *testing.T) {
	document, keyring := setupCredentialAuthorityProbeFixture(t)
	statusCalls := 0
	newHealthyService := func() func(*pgxpool.Pool, *jobs.Repository, *identity.CredentialKeyring) (setupCredentialAuthorityProbeService, error) {
		return func(*pgxpool.Pool, *jobs.Repository, *identity.CredentialKeyring) (setupCredentialAuthorityProbeService, error) {
			return setupCredentialAuthorityProbeServiceFunc(func(context.Context) (credentialkeys.Status, error) {
				statusCalls++
				return credentialkeys.Status{Initialized: true, ConfiguredAuthorityMatches: true, AttestationReady: true}, nil
			}), nil
		}
	}
	dependencies := setupCredentialAuthorityProbeDependencies{
		openPool:  func(context.Context) (*pgxpool.Pool, error) { return &pgxpool.Pool{}, nil },
		closePool: func(*pgxpool.Pool) {},
		loadKeyring: func(got setup.InstallationDocument) (*identity.CredentialKeyring, error) {
			if !reflect.DeepEqual(got, document) {
				t.Fatal("probe received a changed installed authority")
			}
			return keyring, nil
		},
		newJobs:    func(*pgxpool.Pool) (*jobs.Repository, error) { return &jobs.Repository{}, nil },
		newService: newHealthyService(),
	}
	if got := inspectSetupCredentialAuthorityWithDependencies(context.Background(), document, dependencies); got != (setupCredentialAuthorityProbeDTO{Version: setupCredentialAuthorityProbeVersion, Status: setupcheck.StatusPass}) || statusCalls != 1 {
		t.Fatalf("healthy credential observation/calls = %#v/%d", got, statusCalls)
	}

	for _, unhealthy := range []credentialkeys.Status{
		{},
		{Initialized: true, AttestationReady: true},
		{Initialized: true, ConfiguredAuthorityMatches: true},
		{Initialized: true, ConfiguredAuthorityMatches: true, AttestationReady: true, MissingReferencedKeyCount: 1},
		{Initialized: true, ConfiguredAuthorityMatches: true, AttestationReady: true, RetiredPreviousKeyCount: 1},
	} {
		dependencies.newService = func(*pgxpool.Pool, *jobs.Repository, *identity.CredentialKeyring) (setupCredentialAuthorityProbeService, error) {
			return setupCredentialAuthorityProbeServiceFunc(func(context.Context) (credentialkeys.Status, error) { return unhealthy, nil }), nil
		}
		if got := inspectSetupCredentialAuthorityWithDependencies(context.Background(), document, dependencies); got.Status != setupcheck.StatusFail {
			t.Fatalf("unhealthy credential status %#v projected %#v, want fail", unhealthy, got)
		}
	}
	dependencies.newService = func(*pgxpool.Pool, *jobs.Repository, *identity.CredentialKeyring) (setupCredentialAuthorityProbeService, error) {
		return setupCredentialAuthorityProbeServiceFunc(func(context.Context) (credentialkeys.Status, error) {
			return credentialkeys.Status{}, errors.New("private key failure")
		}), nil
	}
	if got := inspectSetupCredentialAuthorityWithDependencies(context.Background(), document, dependencies); got != blockedSetupCredentialAuthorityProbeDTO() {
		t.Fatalf("unavailable credential observation = %#v", got)
	}
	dependencies.newService = newHealthyService()
	for _, test := range []struct {
		name   string
		change func(*setupCredentialAuthorityProbeDependencies)
	}{
		{name: "missing dependencies", change: func(dependencies *setupCredentialAuthorityProbeDependencies) { dependencies.openPool = nil }},
		{name: "database open", change: func(dependencies *setupCredentialAuthorityProbeDependencies) {
			dependencies.openPool = func(context.Context) (*pgxpool.Pool, error) { return nil, errors.New("private database error") }
		}},
		{name: "keyring", change: func(dependencies *setupCredentialAuthorityProbeDependencies) {
			dependencies.loadKeyring = func(setup.InstallationDocument) (*identity.CredentialKeyring, error) {
				return nil, errors.New("private keyring error")
			}
		}},
		{name: "jobs", change: func(dependencies *setupCredentialAuthorityProbeDependencies) {
			dependencies.newJobs = func(*pgxpool.Pool) (*jobs.Repository, error) { return nil, errors.New("private jobs error") }
		}},
		{name: "service", change: func(dependencies *setupCredentialAuthorityProbeDependencies) {
			dependencies.newService = func(*pgxpool.Pool, *jobs.Repository, *identity.CredentialKeyring) (setupCredentialAuthorityProbeService, error) {
				return nil, errors.New("private authority error")
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			failed := dependencies
			failed.newService = newHealthyService()
			test.change(&failed)
			if got := inspectSetupCredentialAuthorityWithDependencies(context.Background(), document, failed); got != blockedSetupCredentialAuthorityProbeDTO() {
				t.Fatalf("unavailable %s observation = %#v", test.name, got)
			}
		})
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if got := inspectSetupCredentialAuthorityWithDependencies(cancelled, document, dependencies); got != blockedSetupCredentialAuthorityProbeDTO() {
		t.Fatalf("cancelled observation = %#v", got)
	}
}

func TestRunSetupCredentialAuthorityProbeUsesStrictRedactedDTO(t *testing.T) {
	document, _ := setupCredentialAuthorityProbeFixture(t)
	called := 0
	inspect := func(ctx context.Context, got setup.InstallationDocument) setupCredentialAuthorityProbeDTO {
		called++
		if ctx.Err() != nil || !reflect.DeepEqual(got, document) {
			t.Fatal("hidden probe received invalid context or authority")
		}
		return setupCredentialAuthorityProbeDTO{Version: setupCredentialAuthorityProbeVersion, Status: setupcheck.StatusFail}
	}
	var stdout bytes.Buffer
	err := runSetupCredentialAuthorityProbeWithDependencies(nil, &stdout, func() bool { return true }, func() (setup.InstallationDocument, bool) { return document, true }, inspect)
	if err != nil || called != 1 || stdout.String() != "{\"version\":1,\"status\":\"fail\"}\n" {
		t.Fatalf("hidden probe error/calls/output = %v/%d/%q", err, called, stdout.String())
	}
	for _, raw := range [][]byte{
		[]byte(`{"version":1,"status":"pass","private":"x"}`),
		[]byte(`{"version":1,"status":"unknown"}`),
		[]byte(`{"version":1,"version":1,"status":"pass"}`),
		[]byte(`{"version":1,"status":"pass"}{}`),
		bytes.Repeat([]byte("x"), maxSetupCredentialAuthorityProbeDTO+1),
	} {
		if _, ok := decodeSetupCredentialAuthorityProbeDTO(raw); ok {
			t.Fatalf("decoded unsafe credential DTO %q", raw)
		}
	}

	called = 0
	for _, test := range []struct {
		name     string
		args     []string
		identity func() bool
		load     func() (setup.InstallationDocument, bool)
		wantErr  error
	}{
		{name: "argument", args: []string{"private"}, identity: func() bool { return true }, load: func() (setup.InstallationDocument, bool) { return document, true }, wantErr: errors.New("setup credential-authority-probe accepts no arguments")},
		{name: "identity", identity: func() bool { return false }, load: func() (setup.InstallationDocument, bool) { return document, true }, wantErr: errSetupCredentialAuthorityProbeUnavailable},
		{name: "authority", identity: func() bool { return true }, load: func() (setup.InstallationDocument, bool) { return setup.InstallationDocument{}, false }, wantErr: errSetupCredentialAuthorityProbeUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			var output bytes.Buffer
			err := runSetupCredentialAuthorityProbeWithDependencies(test.args, &output, test.identity, test.load, inspect)
			if err == nil || err.Error() != test.wantErr.Error() || output.Len() != 0 || called != 0 {
				t.Fatalf("hidden rejection error/output/calls = %v/%q/%d", err, output.String(), called)
			}
		})
	}
}

func TestCredentialAuthorityProbeOutputContainsNoAuthorityDetails(t *testing.T) {
	document, _ := setupCredentialAuthorityProbeFixture(t)
	var stdout bytes.Buffer
	err := runSetupCredentialAuthorityProbeWithDependencies(nil, &stdout, func() bool { return true }, func() (setup.InstallationDocument, bool) { return document, true }, func(context.Context, setup.InstallationDocument) setupCredentialAuthorityProbeDTO {
		return blockedSetupCredentialAuthorityProbeDTO()
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{document.ActiveKeyID, document.ActiveKeyFile, document.PreviousKeyManifestFile, document.Digest, "generation", "missing", "retired", "private"} {
		if strings.Contains(stdout.String(), forbidden) {
			t.Fatalf("credential probe leaked %q in %s", forbidden, stdout.String())
		}
	}
}

func TestRunSetupDispatchesCredentialAuthorityProbeWithoutArgumentLeakage(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := runSetup([]string{"credential-authority-probe", "private-key-or-path"}, &stdout, &stderr)
	if err == nil || err.Error() != "setup credential-authority-probe accepts no arguments" {
		t.Fatalf("hidden dispatch error = %v", err)
	}
	for _, output := range []string{stdout.String(), stderr.String(), err.Error()} {
		if strings.Contains(output, "private-key-or-path") {
			t.Fatalf("hidden dispatch leaked supplied data: %q", output)
		}
	}
}

func setupCredentialAuthorityProbeFixture(t *testing.T) (setup.InstallationDocument, *identity.CredentialKeyring) {
	t.Helper()
	plan, err := setupapply.BuildInitialPlan(setupapply.InitialOptions{
		PublicOrigin: "https://gallery.example.test", ReleaseTrustKeyID: "release-test", ActiveKeyID: "credential-test-key",
	})
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := identity.NewCredentialCipher(plan.Authority.Installation.ActiveKeyID, bytes.Repeat([]byte{0x42}, 32))
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := identity.NewCredentialKeyring(cipher)
	if err != nil {
		t.Fatal(err)
	}
	return plan.Authority.Installation, keyring
}
