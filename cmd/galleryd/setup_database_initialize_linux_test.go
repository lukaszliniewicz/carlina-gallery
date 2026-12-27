//go:build linux

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupapply"
	"golang.org/x/sys/unix"
)

const setupDatabaseInitializeChildProtocolAuthority = "carlina-test-authority-fd3\n"

// init is a deliberately argument-gated test child. The real command always
// supplies these exact arguments, while ordinary go test executions include
// test flags. It validates the inherited descriptors before emitting the
// closed child DTO, without depending on any ambient environment.
func init() {
	if len(os.Args) != 3 || os.Args[1] != "setup" || os.Args[2] != "database-initialize" {
		return
	}
	var authority, candidate, executable unix.Stat_t
	buffer := make([]byte, len(setupDatabaseInitializeChildProtocolAuthority)+1)
	count, readErr := unix.Read(setupDatabaseInitializeAuthorityFD, buffer)
	if readErr != nil || string(buffer[:count]) != setupDatabaseInitializeChildProtocolAuthority ||
		unix.Fstat(setupDatabaseInitializeAuthorityFD, &authority) != nil || unix.Fstat(setupDatabaseInitializeCandidateFD, &candidate) != nil ||
		unix.Stat("/proc/self/exe", &executable) != nil || authority.Dev == candidate.Dev && authority.Ino == candidate.Ino ||
		!sameSetupDatabaseInitializeUnixFileVersion(candidate, executable) {
		os.Exit(125)
	}
	_, _ = os.Stdout.Write([]byte(`{"version":2,"migrations":true,"credential_authority":true,"topology":true,"capabilities":true,"schema":true,"schema_version":1}`))
	os.Exit(0)
}

func TestLinuxSetupDatabaseInitializeRunnerUsesSealedFixedDocument(t *testing.T) {
	document := testSetupDatabaseInitializeDocument(t)
	policy := testSetupDatabaseInitializePolicy()
	candidateExecutable, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer candidateExecutable.Close() //nolint:errcheck
	called := false
	runner := linuxSetupDatabaseInitializeRunner{
		identity: func() (setupProcessIdentity, bool) { return setupProcessIdentity{uid: 1001, gid: 1002}, true },
		authority: func(received setup.InstallationDocument) (*os.File, bool) {
			if !reflect.DeepEqual(received, document) {
				t.Fatal("authority loader received a different sealed document")
			}
			file, err := os.Open(os.DevNull)
			if err != nil {
				t.Fatal(err)
			}
			return file, true
		},
		runChild: func(ctx context.Context, identity setupProcessIdentity, authority, receivedCandidate *os.File, receivedPolicy setupapply.ReleaseDatabaseSchemaPolicy) ([]byte, error) {
			called = true
			if identity != (setupProcessIdentity{uid: 1001, gid: 1002}) || authority == nil || receivedCandidate != candidateExecutable || receivedPolicy != policy {
				t.Fatal("child received uncontrolled parent values")
			}
			deadline, ok := ctx.Deadline()
			if !ok || time.Until(deadline) <= 0 || time.Until(deadline) > setupDatabaseInitializeTimeout+time.Second {
				t.Fatal("child context is not bounded")
			}
			return []byte(`{"version":2,"migrations":true,"credential_authority":true,"topology":true,"capabilities":true,"schema":true,"schema_version":1}`), nil
		},
	}
	result, err := runner.InitializeReleaseDatabase(context.Background(), document, candidateExecutable, policy)
	if err != nil || !called || result != (setupapply.ReleaseDatabaseResult{SchemaVersion: 1}) {
		t.Fatalf("runner result=%#v err=%v called=%v", result, err, called)
	}

	for _, mutate := range []func(*setup.InstallationDocument){
		func(document *setup.InstallationDocument) { document.ActiveKeyID = "other.key" },
		func(document *setup.InstallationDocument) { document.ActiveKeyFile = "/etc/carlina-gallery/other.key" },
	} {
		documentCandidate := document
		mutate(&documentCandidate)
		if documentCandidate.ActiveKeyFile != document.ActiveKeyFile {
			sealed, sealErr := setup.SealInstallationDocument(documentCandidate)
			if sealErr != nil {
				t.Fatal(sealErr)
			}
			documentCandidate = sealed
		}
		called = false
		if _, initializeErr := runner.InitializeReleaseDatabase(context.Background(), documentCandidate, candidateExecutable, policy); !errors.Is(initializeErr, errSetupDatabaseInitializeUnavailable) || called {
			t.Fatalf("invalid document error=%v child=%v", initializeErr, called)
		}
	}

	failing := runner
	failing.runChild = func(context.Context, setupProcessIdentity, *os.File, *os.File, setupapply.ReleaseDatabaseSchemaPolicy) ([]byte, error) {
		return nil, errors.New("host=/private key-id=private")
	}
	if _, initializeErr := failing.InitializeReleaseDatabase(context.Background(), document, candidateExecutable, policy); !errors.Is(initializeErr, errSetupDatabaseInitializeUnavailable) ||
		strings.Contains(initializeErr.Error(), "/private") || strings.Contains(initializeErr.Error(), "key-id") {
		t.Fatalf("child failure leaked through parent: %v", initializeErr)
	}
}

func TestLinuxSetupDatabaseInitializeRunnerMapsChildLaunchAndProtocolFailures(t *testing.T) {
	document := testSetupDatabaseInitializeDocument(t)
	policy := testSetupDatabaseInitializePolicy()
	candidate, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer candidate.Close() //nolint:errcheck
	for _, test := range []struct {
		name   string
		output []byte
		err    error
	}{
		{name: "nonzero", err: errors.New("private child stderr")},
		{name: "malformed", output: []byte(`{"version":3,"status":"completed"}`)},
		{name: "unknown", output: []byte(`{"version":3,"status":"completed","schema_version":1,"private":"x"}`)},
	} {
		t.Run(test.name, func(t *testing.T) {
			runner := linuxSetupDatabaseInitializeRunner{
				identity: func() (setupProcessIdentity, bool) { return setupProcessIdentity{uid: 1001, gid: 1002}, true },
				authority: func(setup.InstallationDocument) (*os.File, bool) {
					file, err := os.Open(os.DevNull)
					return file, err == nil
				},
				runChild: func(context.Context, setupProcessIdentity, *os.File, *os.File, setupapply.ReleaseDatabaseSchemaPolicy) ([]byte, error) {
					return test.output, test.err
				},
				diagnostic: &setupDatabaseInitializeDiagnosticState{},
			}
			if _, err := runner.InitializeReleaseDatabase(context.Background(), document, candidate, policy); !errors.Is(err, errSetupDatabaseInitializeUnavailable) {
				t.Fatalf("InitializeReleaseDatabase() error = %v", err)
			}
			diagnostic, ok := runner.setupDatabaseInitializeDiagnostic()
			if !ok || diagnostic.Checkpoint != setupDatabaseInitializeCheckpointLaunchProtocol || !diagnostic.valid() {
				t.Fatalf("diagnostic = %#v, %v", diagnostic, ok)
			}
		})
	}
}

func TestLinuxSetupDatabaseInitializeRunnerMapsPolicyMismatchToProtocol(t *testing.T) {
	document := testSetupDatabaseInitializeDocument(t)
	candidate, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer candidate.Close() //nolint:errcheck
	runner := linuxSetupDatabaseInitializeRunner{
		identity: func() (setupProcessIdentity, bool) { return setupProcessIdentity{uid: 1001, gid: 1002}, true },
		authority: func(setup.InstallationDocument) (*os.File, bool) {
			file, err := os.Open(os.DevNull)
			return file, err == nil
		},
		runChild: func(context.Context, setupProcessIdentity, *os.File, *os.File, setupapply.ReleaseDatabaseSchemaPolicy) ([]byte, error) {
			return []byte(`{"version":3,"status":"completed","schema_version":2}`), nil
		},
		diagnostic: &setupDatabaseInitializeDiagnosticState{},
	}
	policy := setupapply.ReleaseDatabaseSchemaPolicy{CandidateMinimum: 1, CandidateMaximum: 1}
	if _, err := runner.InitializeReleaseDatabase(context.Background(), document, candidate, policy); !errors.Is(err, errSetupDatabaseInitializeUnavailable) {
		t.Fatalf("InitializeReleaseDatabase() error = %v", err)
	}
	diagnostic, ok := runner.setupDatabaseInitializeDiagnostic()
	if !ok || diagnostic.Checkpoint != setupDatabaseInitializeCheckpointLaunchProtocol || !diagnostic.valid() {
		t.Fatalf("diagnostic = %#v, %v", diagnostic, ok)
	}
}

func TestLinuxSetupDatabaseInitializeRunnerAcceptsHistoricalV3OnlyForLegacyPolicy(t *testing.T) {
	document := testSetupDatabaseInitializeDocument(t)
	candidate, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer candidate.Close() //nolint:errcheck
	runner := linuxSetupDatabaseInitializeRunner{
		identity: func() (setupProcessIdentity, bool) { return setupProcessIdentity{uid: 1001, gid: 1002}, true },
		authority: func(setup.InstallationDocument) (*os.File, bool) {
			file, openErr := os.Open(os.DevNull)
			return file, openErr == nil
		},
		runChild: func(context.Context, setupProcessIdentity, *os.File, *os.File, setupapply.ReleaseDatabaseSchemaPolicy) ([]byte, error) {
			return []byte(`{"version":3,"status":"completed","schema_version":1}`), nil
		},
		diagnostic: &setupDatabaseInitializeDiagnosticState{},
	}
	legacy := setupapply.ReleaseDatabaseSchemaPolicy{CandidateMinimum: 1, CandidateMaximum: 1}
	if _, err := runner.InitializeReleaseDatabase(context.Background(), document, candidate, legacy); err != nil {
		t.Fatalf("legacy v3 success = %v", err)
	}
	forward := legacy
	forward.ForwardAware = true
	if _, err := runner.InitializeReleaseDatabase(context.Background(), document, candidate, forward); !errors.Is(err, errSetupDatabaseInitializeUnavailable) {
		t.Fatalf("forward v3 success = %v", err)
	}
}

func TestNewSetupDatabaseInitializeRunnerProvidesReleaseBridge(t *testing.T) {
	if newSetupDatabaseInitializeRunner() == nil {
		t.Fatal("candidate database bridge runner is nil")
	}
}

func TestSetupDatabaseInitializeChildCommandIsFixedAndPrivate(t *testing.T) {
	identity := setupProcessIdentity{uid: 1001, gid: 1002}
	policy := testSetupDatabaseInitializePolicy()
	authority, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer authority.Close() //nolint:errcheck
	candidate, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer candidate.Close() //nolint:errcheck
	command, stdout, stderr, err := newSetupDatabaseInitializeCommand(context.Background(), identity, authority, candidate, policy)
	if err != nil {
		t.Fatal(err)
	}
	if command.Path != setupDatabaseInitializeCandidateExecutablePath || command.Dir != "/" ||
		!reflect.DeepEqual(command.Args, []string{setupDatabaseInitializeCandidateExecutablePath, "setup", "database-initialize"}) {
		t.Fatalf("child command = path=%q dir=%q args=%q", command.Path, command.Dir, command.Args)
	}
	wantEnv := []string{"LC_ALL=C", "LANG=C", "CARLINA_SETUP_SCHEMA_POLICY=1:1:1:0:0:0"}
	if !reflect.DeepEqual(command.Env, wantEnv) {
		t.Fatalf("child environment = %q", command.Env)
	}
	if len(command.ExtraFiles) != 2 || command.ExtraFiles[0] != authority || command.ExtraFiles[1] != candidate {
		t.Fatalf("child authority descriptor = %#v", command.ExtraFiles)
	}
	if command.SysProcAttr == nil || command.SysProcAttr.Credential == nil || command.SysProcAttr.Credential.Uid != identity.uid ||
		command.SysProcAttr.Credential.Gid != identity.gid || len(command.SysProcAttr.Credential.Groups) != 0 {
		t.Fatal("child credential did not clear supplementary groups")
	}
	if _, err := stdout.Write([]byte(strings.Repeat("x", maxSetupDatabaseInitializeDTO+1))); err != nil || !stdout.Truncated() ||
		len(stdout.Bytes()) != maxSetupDatabaseInitializeDTO {
		t.Fatalf("stdout bound err=%v truncated=%v length=%d", err, stdout.Truncated(), len(stdout.Bytes()))
	}
	if _, err := stderr.Write([]byte(strings.Repeat("x", maxSetupDatabaseInitializeDTO+1))); err != nil || !stderr.Truncated() {
		t.Fatalf("stderr bound err=%v truncated=%v", err, stderr.Truncated())
	}
	for _, invalid := range []struct {
		identity  setupProcessIdentity
		authority *os.File
		candidate *os.File
		policy    setupapply.ReleaseDatabaseSchemaPolicy
	}{
		{identity, nil, candidate, policy},
		{setupProcessIdentity{}, authority, candidate, policy},
		{identity, authority, nil, policy},
		{identity, authority, candidate, setupapply.ReleaseDatabaseSchemaPolicy{}},
	} {
		if _, _, _, commandErr := newSetupDatabaseInitializeCommand(context.Background(), invalid.identity, invalid.authority, invalid.candidate, invalid.policy); !errors.Is(commandErr, errSetupDatabaseInitializeUnavailable) {
			t.Fatalf("invalid child command error = %v", commandErr)
		}
	}
}

func TestSetupDatabaseInitializeChildExecutesCandidateWithOrderedDescriptors(t *testing.T) {
	directory := t.TempDir()
	authorityPath := filepath.Join(directory, "authority")
	if err := os.WriteFile(authorityPath, []byte(setupDatabaseInitializeChildProtocolAuthority), 0o600); err != nil {
		t.Fatal(err)
	}
	authority, err := os.Open(authorityPath)
	if err != nil {
		t.Fatal(err)
	}
	defer authority.Close() //nolint:errcheck
	candidatePath, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := os.Open(candidatePath)
	if err != nil {
		t.Fatal(err)
	}
	defer candidate.Close() //nolint:errcheck
	identity := setupProcessIdentity{uid: uint32(os.Geteuid()), gid: uint32(os.Getegid())}
	if identity.uid == 0 || identity.gid == 0 {
		identity = setupProcessIdentity{uid: 65534, gid: 65534}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	command, stdout, stderr, err := newSetupDatabaseInitializeCommand(ctx, identity, authority, candidate, testSetupDatabaseInitializePolicy())
	if err != nil {
		t.Fatal(err)
	}
	// The production command must clear supplementary groups, which requires
	// CAP_SETGID even when the requested uid/gid are the current test user.
	// Keep the independently asserted production credential above, but execute
	// this lower-level descriptor protocol probe without that privileged step.
	command.SysProcAttr = nil
	if err := command.Run(); err != nil || stdout.Truncated() || stderr.Truncated() {
		t.Fatalf("candidate fork/exec error=%v stdout=%q stderr=%q", err, stdout.Bytes(), stderr.Bytes())
	}
	output := stdout.Bytes()
	if want := []byte(`{"version":2,"migrations":true,"credential_authority":true,"topology":true,"capabilities":true,"schema":true,"schema_version":1}`); !bytes.Equal(output, want) {
		t.Fatalf("candidate output=%q want=%q", output, want)
	}
}

func TestSetupDatabaseInitializeCandidateDescriptorBindsExecutable(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	owner := setupDatabaseInitializeAuthorityOwner{uid: os.Geteuid(), gid: os.Getegid()}
	fd := openSetupDatabaseInitializeAuthorityTestFD(t, executable, unix.O_RDONLY|unix.O_NOFOLLOW)
	if !loadSetupDatabaseInitializeCandidateFromFD(fd, executable, owner) {
		_ = unix.Close(fd)
		t.Fatal("matching executable descriptor was rejected")
	}
	if err := unix.Close(fd); err != nil {
		t.Fatal(err)
	}
	if loadSetupDatabaseInitializeCandidateFromFD(-1, executable, owner) {
		t.Fatal("missing candidate descriptor was accepted")
	}
	pathFD := openSetupDatabaseInitializeAuthorityTestFD(t, executable, unix.O_PATH|unix.O_NOFOLLOW)
	if loadSetupDatabaseInitializeCandidateFromFD(pathFD, executable, owner) {
		t.Fatal("O_PATH candidate descriptor was accepted")
	}
	if err := unix.Close(pathFD); err != nil {
		t.Fatal(err)
	}
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	if loadSetupDatabaseInitializeCandidateFromFD(int(devNull.Fd()), executable, owner) {
		_ = devNull.Close()
		t.Fatal("unrelated candidate descriptor was accepted")
	}
	if err := devNull.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestSetupDatabaseInitializeAuthorityDescriptorIsNamedAndPrivate(t *testing.T) {
	document := testSetupDatabaseInitializeDocument(t)
	encoded, err := setup.MarshalInstallationDocument(document)
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	installed := filepath.Join(directory, "setup.json")
	writeSetupDatabaseInitializeAuthorityFile(t, installed, encoded, 0o600)
	owner := setupDatabaseInitializeAuthorityOwner{uid: os.Geteuid(), gid: os.Getegid()}

	parentFD, ok := openSetupDatabaseInitializeAuthorityAt(installed, owner, encoded)
	if !ok || parentFD == nil {
		t.Fatal("parent did not accept exact canonical authority")
	}
	if err := parentFD.Close(); err != nil {
		t.Fatal(err)
	}

	fd := openSetupDatabaseInitializeAuthorityTestFD(t, installed, unix.O_RDONLY|unix.O_NOFOLLOW)
	loaded, ok := loadSetupDatabaseInitializeAuthorityFromFD(fd, installed, owner)
	if err := unix.Close(fd); err != nil {
		t.Fatal(err)
	}
	if !ok || !reflect.DeepEqual(loaded, document) {
		t.Fatalf("trusted descriptor loaded=%#v ok=%v", loaded, ok)
	}

	if _, ok := loadSetupDatabaseInitializeAuthorityFromFD(-1, installed, owner); ok {
		t.Fatal("missing descriptor was accepted")
	}
	pathFD := openSetupDatabaseInitializeAuthorityTestFD(t, installed, unix.O_PATH|unix.O_NOFOLLOW)
	if _, ok := loadSetupDatabaseInitializeAuthorityFromFD(pathFD, installed, owner); ok {
		t.Fatal("O_PATH descriptor was accepted")
	}
	if err := unix.Close(pathFD); err != nil {
		t.Fatal(err)
	}

	unrelated := filepath.Join(directory, "unrelated.json")
	writeSetupDatabaseInitializeAuthorityFile(t, unrelated, encoded, 0o600)
	unrelatedFD := openSetupDatabaseInitializeAuthorityTestFD(t, unrelated, unix.O_RDONLY|unix.O_NOFOLLOW)
	if _, ok := loadSetupDatabaseInitializeAuthorityFromFD(unrelatedFD, installed, owner); ok {
		t.Fatal("unrelated descriptor was accepted")
	}
	if err := unix.Close(unrelatedFD); err != nil {
		t.Fatal(err)
	}

	different := document
	different.ActiveKeyID = "other.key"
	different, err = setup.SealInstallationDocument(different)
	if err != nil {
		t.Fatal(err)
	}
	differentEncoded, err := setup.MarshalInstallationDocument(different)
	if err != nil {
		t.Fatal(err)
	}
	if opened, ok := openSetupDatabaseInitializeAuthorityAt(installed, owner, differentEncoded); ok || opened != nil {
		if opened != nil {
			_ = opened.Close()
		}
		t.Fatal("mismatched sealed document was accepted by parent")
	}

	if err := os.Chmod(installed, 0o644); err != nil {
		t.Fatal(err)
	}
	modeFD := openSetupDatabaseInitializeAuthorityTestFD(t, installed, unix.O_RDONLY|unix.O_NOFOLLOW)
	if _, ok := loadSetupDatabaseInitializeAuthorityFromFD(modeFD, installed, owner); ok {
		t.Fatal("wrong-mode descriptor was accepted")
	}
	if err := unix.Close(modeFD); err != nil {
		t.Fatal(err)
	}
	if _, ok := openSetupDatabaseInitializeAuthorityAt(installed, owner, encoded); ok {
		t.Fatal("parent accepted wrong-mode authority")
	}

	if err := os.Chmod(installed, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := openSetupDatabaseInitializeAuthorityAt(installed, setupDatabaseInitializeAuthorityOwner{uid: owner.uid + 1, gid: owner.gid}, encoded); ok {
		t.Fatal("parent accepted wrong-owner authority")
	}
	wrongOwnerFD := openSetupDatabaseInitializeAuthorityTestFD(t, installed, unix.O_RDONLY|unix.O_NOFOLLOW)
	if _, ok := loadSetupDatabaseInitializeAuthorityFromFD(wrongOwnerFD, installed, setupDatabaseInitializeAuthorityOwner{uid: owner.uid + 1, gid: owner.gid}); ok {
		t.Fatal("wrong-owner descriptor was accepted")
	}
	if err := unix.Close(wrongOwnerFD); err != nil {
		t.Fatal(err)
	}

	symlinkPath := filepath.Join(directory, "setup-link.json")
	if err := os.Symlink(installed, symlinkPath); err != nil {
		t.Fatal(err)
	}
	if _, ok := openSetupDatabaseInitializeAuthorityAt(symlinkPath, owner, encoded); ok {
		t.Fatal("parent accepted symlink authority")
	}
	symlinkFD := openSetupDatabaseInitializeAuthorityTestFD(t, installed, unix.O_RDONLY|unix.O_NOFOLLOW)
	if _, ok := loadSetupDatabaseInitializeAuthorityFromFD(symlinkFD, symlinkPath, owner); ok {
		t.Fatal("child accepted a symlinked installed authority name")
	}
	if err := unix.Close(symlinkFD); err != nil {
		t.Fatal(err)
	}
}

func writeSetupDatabaseInitializeAuthorityFile(t *testing.T, path string, contents []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, contents, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func openSetupDatabaseInitializeAuthorityTestFD(t *testing.T, path string, flags int) int {
	t.Helper()
	fd, err := unix.Open(path, flags|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	return fd
}

func testSetupDatabaseInitializeDocument(t *testing.T) setup.InstallationDocument {
	t.Helper()
	plan, err := setupapply.BuildInitialPlan(setupapply.InitialOptions{
		PublicOrigin:            "https://gallery.example.test",
		ReleaseTrustKeyID:       "release-test",
		ActiveKeyID:             "active.key-1",
		AllowedNextcloudOrigins: []string{},
	})
	if err != nil {
		t.Fatalf("BuildInitialPlan() error = %v", err)
	}
	return plan.Authority.Installation
}
