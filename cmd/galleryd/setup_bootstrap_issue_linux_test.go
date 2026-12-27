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

const (
	setupBootstrapIssueChildProtocolAuthority = "carlina-bootstrap-authority-fd3\n"
	setupBootstrapIssueChildProtocolProof     = "CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC"
)

// init is an argument-gated safe fork/exec probe. It proves the real command
// uses fd3 authority, fd4 executable self-binding, and fd5 proof sink order;
// it never invokes the database child path or prints a proof.
func init() {
	if len(os.Args) != 3 || os.Args[1] != "setup" || (os.Args[2] != "bootstrap-issue" && os.Args[2] != "bootstrap-rotate" && os.Args[2] != "bootstrap-verify") {
		return
	}
	buffer := make([]byte, len(setupBootstrapIssueChildProtocolAuthority)+1)
	count, readErr := unix.Read(setupDatabaseInitializeAuthorityFD, buffer)
	var candidate, executable, sink unix.Stat_t
	if readErr != nil || string(buffer[:count]) != setupBootstrapIssueChildProtocolAuthority ||
		unix.Fstat(setupDatabaseInitializeCandidateFD, &candidate) != nil || unix.Stat("/proc/self/exe", &executable) != nil ||
		!sameSetupDatabaseInitializeUnixFileVersion(candidate, executable) || unix.Fstat(setupBootstrapIssueProofSinkFD, &sink) != nil ||
		uint32(sink.Mode)&unix.S_IFMT != unix.S_IFREG {
		os.Exit(125)
	}
	if os.Args[2] == "bootstrap-verify" {
		if sink.Size != int64(len(setupBootstrapIssueChildProtocolProof)) {
			os.Exit(126)
		}
		proof := make([]byte, len(setupBootstrapIssueChildProtocolProof))
		if _, err := unix.Seek(setupBootstrapIssueProofSinkFD, 0, 0); err != nil || readProofFD(setupBootstrapIssueProofSinkFD, proof) != nil || string(proof) != setupBootstrapIssueChildProtocolProof {
			os.Exit(127)
		}
		_, _ = os.Stdout.Write([]byte(`{"version":1,"status":"usable"}`))
		os.Exit(0)
	}
	if sink.Size != 0 {
		os.Exit(126)
	}
	if _, err := unix.Write(setupBootstrapIssueProofSinkFD, []byte(setupBootstrapIssueChildProtocolProof)); err != nil {
		os.Exit(126)
	}
	_, _ = os.Stdout.Write([]byte(`{"version":1,"status":"issued"}`))
	os.Exit(0)
}

func readProofFD(fd int, target []byte) error {
	for len(target) > 0 {
		count, err := unix.Read(fd, target)
		if err != nil || count <= 0 {
			return errors.New("read proof")
		}
		target = target[count:]
	}
	return nil
}

func TestLinuxSetupBootstrapIssueRunnerUsesOnlyProtectedDescriptors(t *testing.T) {
	document := testSetupDatabaseInitializeDocument(t)
	candidate, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer candidate.Close() //nolint:errcheck
	sink, err := os.CreateTemp(t.TempDir(), "proof")
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close() //nolint:errcheck
	called := false
	runner := linuxSetupBootstrapIssueRunner{
		identity: func() (setupProcessIdentity, bool) { return setupProcessIdentity{uid: 1001, gid: 1002}, true },
		authority: func(received setup.InstallationDocument) (*os.File, bool) {
			if !reflect.DeepEqual(received, document) {
				t.Fatal("authority loader received a different sealed document")
			}
			file, openErr := os.Open(os.DevNull)
			if openErr != nil {
				t.Fatal(openErr)
			}
			return file, true
		},
		runChild: func(ctx context.Context, identity setupProcessIdentity, authority, receivedCandidate, receivedSink *os.File) ([]byte, error) {
			called = true
			if identity != (setupProcessIdentity{uid: 1001, gid: 1002}) || authority == nil || receivedCandidate != candidate || receivedSink != sink {
				t.Fatal("child received uncontrolled values")
			}
			if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) <= 0 || time.Until(deadline) > setupBootstrapIssueTimeout+time.Second {
				t.Fatal("child context is not bounded")
			}
			return []byte(`{"version":1,"status":"issued"}`), nil
		},
	}
	result, err := runner.IssueBootstrapProof(context.Background(), document, candidate, sink)
	if err != nil || !called || result != (setupapply.BootstrapProofIssueResult{Status: setupapply.BootstrapProofIssueStatusIssued}) {
		t.Fatalf("runner result=%#v err=%v called=%v", result, err, called)
	}
	if _, err := runner.IssueBootstrapProof(context.Background(), document, candidate, nil); !errors.Is(err, errSetupBootstrapIssueUnavailable) {
		t.Fatalf("nil sink error = %v", err)
	}
}

func TestLinuxSetupBootstrapIssueRunnerRotatesOnlyThroughProtectedDescriptors(t *testing.T) {
	document := testSetupDatabaseInitializeDocument(t)
	candidate, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer candidate.Close() //nolint:errcheck
	sink, err := os.CreateTemp(t.TempDir(), "proof")
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close() //nolint:errcheck
	called := false
	runner := linuxSetupBootstrapIssueRunner{
		identity: func() (setupProcessIdentity, bool) { return setupProcessIdentity{uid: 1001, gid: 1002}, true },
		authority: func(setup.InstallationDocument) (*os.File, bool) {
			file, openErr := os.Open(os.DevNull)
			return file, openErr == nil
		},
		runRotateChild: func(ctx context.Context, identity setupProcessIdentity, authority, receivedCandidate, receivedSink *os.File) ([]byte, error) {
			called = true
			if ctx.Err() != nil || identity != (setupProcessIdentity{uid: 1001, gid: 1002}) || authority == nil || receivedCandidate != candidate || receivedSink != sink {
				t.Fatal("rotation child received uncontrolled values")
			}
			return []byte(`{"version":1,"status":"issued"}`), nil
		},
	}
	result, err := runner.RotateBootstrapProof(context.Background(), document, candidate, sink)
	if err != nil || !called || result.Status != setupapply.BootstrapProofIssueStatusIssued {
		t.Fatalf("rotate result=%#v err=%v called=%v", result, err, called)
	}
}

func TestLinuxSetupBootstrapIssueRunnerVerifiesOnlyProtectedDescriptors(t *testing.T) {
	document := testSetupDatabaseInitializeDocument(t)
	candidate, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer candidate.Close() //nolint:errcheck
	proof, err := os.CreateTemp(t.TempDir(), "proof")
	if err != nil {
		t.Fatal(err)
	}
	defer proof.Close() //nolint:errcheck
	called := false
	runner := linuxSetupBootstrapIssueRunner{
		identity: func() (setupProcessIdentity, bool) { return setupProcessIdentity{uid: 1001, gid: 1002}, true },
		authority: func(setup.InstallationDocument) (*os.File, bool) {
			file, openErr := os.Open(os.DevNull)
			if openErr != nil {
				t.Fatal(openErr)
			}
			return file, true
		},
		runVerifyChild: func(ctx context.Context, identity setupProcessIdentity, authority, receivedCandidate, receivedProof *os.File) ([]byte, error) {
			called = true
			if identity != (setupProcessIdentity{uid: 1001, gid: 1002}) || authority == nil || receivedCandidate != candidate || receivedProof != proof || ctx.Err() != nil {
				t.Fatal("verification child received uncontrolled values")
			}
			return []byte(`{"version":1,"status":"usable"}`), nil
		},
	}
	result, err := runner.VerifyBootstrapProof(context.Background(), document, candidate, proof)
	if err != nil || !called || result != (setupapply.BootstrapProofVerificationResult{Status: setupapply.BootstrapProofVerificationStatusUsable}) {
		t.Fatalf("verify result=%#v err=%v called=%v", result, err, called)
	}
}

func TestSetupBootstrapIssueCommandBindsFDsAndExecutesCandidate(t *testing.T) {
	directory := t.TempDir()
	authorityPath := filepath.Join(directory, "authority")
	if err := os.WriteFile(authorityPath, []byte(setupBootstrapIssueChildProtocolAuthority), 0o600); err != nil {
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
	sinkPath := filepath.Join(directory, "proof")
	if err := os.WriteFile(sinkPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	sink, err := os.OpenFile(sinkPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close() //nolint:errcheck
	identity := setupProcessIdentity{uid: uint32(os.Geteuid()), gid: uint32(os.Getegid())}
	if identity.uid == 0 || identity.gid == 0 {
		identity = setupProcessIdentity{uid: 65534, gid: 65534}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	command, stdout, stderr, err := newSetupBootstrapIssueCommand(ctx, identity, authority, candidate, sink)
	if err != nil {
		t.Fatal(err)
	}
	if command.Path != setupDatabaseInitializeCandidateExecutablePath || command.Dir != "/" ||
		!reflect.DeepEqual(command.Args, []string{setupDatabaseInitializeCandidateExecutablePath, "setup", "bootstrap-issue"}) ||
		!reflect.DeepEqual(command.Env, []string{"LC_ALL=C", "LANG=C"}) || len(command.ExtraFiles) != 3 ||
		command.ExtraFiles[0] != authority || command.ExtraFiles[1] != candidate || command.ExtraFiles[2] != sink {
		t.Fatalf("protected command shape path=%q args=%q env=%q fds=%#v", command.Path, command.Args, command.Env, command.ExtraFiles)
	}
	if command.SysProcAttr == nil || command.SysProcAttr.Credential == nil || command.SysProcAttr.Credential.Uid != identity.uid ||
		command.SysProcAttr.Credential.Gid != identity.gid || len(command.SysProcAttr.Credential.Groups) != 0 {
		t.Fatal("command did not clear service supplementary groups")
	}
	command.SysProcAttr = nil // execute the independently-asserted protocol without CAP_SETGID.
	if err := command.Run(); err != nil || stdout.Truncated() || stderr.Truncated() || !bytes.Equal(stdout.Bytes(), []byte(`{"version":1,"status":"issued"}`)) {
		t.Fatalf("fork/exec protocol error=%v stdout=%q stderr=%q", err, stdout.Bytes(), stderr.Bytes())
	}
	contents, err := os.ReadFile(sinkPath)
	if err != nil || string(contents) != setupBootstrapIssueChildProtocolProof || strings.Contains(string(contents), "\n") {
		t.Fatalf("proof sink contents invalid: %v", err)
	}
}

func TestSetupBootstrapRotateCommandBindsFDsAndExecutesCandidate(t *testing.T) {
	directory := t.TempDir()
	authorityPath := filepath.Join(directory, "authority")
	if err := os.WriteFile(authorityPath, []byte(setupBootstrapIssueChildProtocolAuthority), 0o600); err != nil {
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
	sinkPath := filepath.Join(directory, "proof")
	if err := os.WriteFile(sinkPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	sink, err := os.OpenFile(sinkPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close() //nolint:errcheck
	identity := setupProcessIdentity{uid: uint32(os.Geteuid()), gid: uint32(os.Getegid())}
	if identity.uid == 0 || identity.gid == 0 {
		identity = setupProcessIdentity{uid: 65534, gid: 65534}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	command, stdout, stderr, err := newSetupBootstrapRotateCommand(ctx, identity, authority, candidate, sink)
	if err != nil {
		t.Fatal(err)
	}
	if command.Path != setupDatabaseInitializeCandidateExecutablePath || command.Dir != "/" ||
		!reflect.DeepEqual(command.Args, []string{setupDatabaseInitializeCandidateExecutablePath, "setup", "bootstrap-rotate"}) ||
		!reflect.DeepEqual(command.Env, []string{"LC_ALL=C", "LANG=C"}) || len(command.ExtraFiles) != 3 ||
		command.ExtraFiles[0] != authority || command.ExtraFiles[1] != candidate || command.ExtraFiles[2] != sink {
		t.Fatalf("protected rotate command shape path=%q args=%q env=%q fds=%#v", command.Path, command.Args, command.Env, command.ExtraFiles)
	}
	command.SysProcAttr = nil
	if err := command.Run(); err != nil || stdout.Truncated() || stderr.Truncated() || !bytes.Equal(stdout.Bytes(), []byte(`{"version":1,"status":"issued"}`)) {
		t.Fatalf("rotate fork/exec protocol error=%v stdout=%q stderr=%q", err, stdout.Bytes(), stderr.Bytes())
	}
	contents, err := os.ReadFile(sinkPath)
	if err != nil || string(contents) != setupBootstrapIssueChildProtocolProof {
		t.Fatalf("rotation proof sink contents invalid: %v", err)
	}
}

func TestSetupBootstrapVerifyCommandBindsFDsAndExecutesCandidate(t *testing.T) {
	directory := t.TempDir()
	authorityPath := filepath.Join(directory, "authority")
	if err := os.WriteFile(authorityPath, []byte(setupBootstrapIssueChildProtocolAuthority), 0o600); err != nil {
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
	proofPath := filepath.Join(directory, "proof")
	if err := os.WriteFile(proofPath, []byte(setupBootstrapIssueChildProtocolProof), 0o600); err != nil {
		t.Fatal(err)
	}
	proof, err := os.Open(proofPath)
	if err != nil {
		t.Fatal(err)
	}
	defer proof.Close() //nolint:errcheck
	identity := setupProcessIdentity{uid: uint32(os.Geteuid()), gid: uint32(os.Getegid())}
	if identity.uid == 0 || identity.gid == 0 {
		identity = setupProcessIdentity{uid: 65534, gid: 65534}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	command, stdout, stderr, err := newSetupBootstrapVerifyCommand(ctx, identity, authority, candidate, proof)
	if err != nil {
		t.Fatal(err)
	}
	if command.Path != setupDatabaseInitializeCandidateExecutablePath || command.Dir != "/" ||
		!reflect.DeepEqual(command.Args, []string{setupDatabaseInitializeCandidateExecutablePath, "setup", "bootstrap-verify"}) ||
		!reflect.DeepEqual(command.Env, []string{"LC_ALL=C", "LANG=C"}) || len(command.ExtraFiles) != 3 ||
		command.ExtraFiles[0] != authority || command.ExtraFiles[1] != candidate || command.ExtraFiles[2] != proof {
		t.Fatalf("protected verify command shape path=%q args=%q env=%q fds=%#v", command.Path, command.Args, command.Env, command.ExtraFiles)
	}
	command.SysProcAttr = nil
	if err := command.Run(); err != nil || stdout.Truncated() || stderr.Truncated() || !bytes.Equal(stdout.Bytes(), []byte(`{"version":1,"status":"usable"}`)) {
		t.Fatalf("verify fork/exec protocol error=%v stdout=%q stderr=%q", err, stdout.Bytes(), stderr.Bytes())
	}
	contents, err := os.ReadFile(proofPath)
	if err != nil || string(contents) != setupBootstrapIssueChildProtocolProof {
		t.Fatalf("verify child altered proof sink: %v", err)
	}
}

func TestSetupBootstrapIssueProofSinkDescriptorRejectsUntrustedFDs(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "sink")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	owner := setupDatabaseInitializeAuthorityOwner{uid: os.Geteuid(), gid: os.Getegid()}
	fd := openSetupDatabaseInitializeAuthorityTestFD(t, path, unix.O_RDWR|unix.O_NOFOLLOW)
	if loaded, ok := loadSetupBootstrapIssueProofSinkFromFD(fd, owner); !ok || loaded != fd {
		_ = unix.Close(fd)
		t.Fatal("matching empty sink descriptor rejected")
	}
	if err := unix.Close(fd); err != nil {
		t.Fatal(err)
	}
	pathFD := openSetupDatabaseInitializeAuthorityTestFD(t, path, unix.O_PATH|unix.O_NOFOLLOW)
	if _, ok := loadSetupBootstrapIssueProofSinkFromFD(pathFD, owner); ok {
		_ = unix.Close(pathFD)
		t.Fatal("O_PATH sink was accepted")
	}
	if err := unix.Close(pathFD); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	nonempty := openSetupDatabaseInitializeAuthorityTestFD(t, path, unix.O_RDWR|unix.O_NOFOLLOW)
	if _, ok := loadSetupBootstrapIssueProofSinkFromFD(nonempty, owner); ok {
		_ = unix.Close(nonempty)
		t.Fatal("nonempty sink was accepted")
	}
	if err := unix.Close(nonempty); err != nil {
		t.Fatal(err)
	}
}

func TestSetupBootstrapVerifyProofDescriptorRejectsUntrustedFDs(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "proof")
	if err := os.WriteFile(path, []byte(setupBootstrapIssueTestProof), 0o600); err != nil {
		t.Fatal(err)
	}
	owner := setupDatabaseInitializeAuthorityOwner{uid: os.Geteuid(), gid: os.Getegid()}
	fd := openSetupDatabaseInitializeAuthorityTestFD(t, path, unix.O_RDONLY|unix.O_NOFOLLOW)
	if loaded, ok := loadSetupBootstrapVerifyProofFromFD(fd, owner); !ok || loaded != fd {
		_ = unix.Close(fd)
		t.Fatal("matching proof descriptor rejected")
	}
	if err := unix.Close(fd); err != nil {
		t.Fatal(err)
	}
	pathFD := openSetupDatabaseInitializeAuthorityTestFD(t, path, unix.O_PATH|unix.O_NOFOLLOW)
	if _, ok := loadSetupBootstrapVerifyProofFromFD(pathFD, owner); ok {
		_ = unix.Close(pathFD)
		t.Fatal("O_PATH proof was accepted")
	}
	if err := unix.Close(pathFD); err != nil {
		t.Fatal(err)
	}
	writeOnly := openSetupDatabaseInitializeAuthorityTestFD(t, path, unix.O_WRONLY|unix.O_NOFOLLOW)
	if _, ok := loadSetupBootstrapVerifyProofFromFD(writeOnly, owner); ok {
		_ = unix.Close(writeOnly)
		t.Fatal("write-only proof descriptor was accepted")
	}
	if err := unix.Close(writeOnly); err != nil {
		t.Fatal(err)
	}
}
