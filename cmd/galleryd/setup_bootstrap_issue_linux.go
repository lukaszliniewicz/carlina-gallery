//go:build linux

package main

import (
	"context"
	"io"
	"os"
	"os/exec"
	"syscall"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupapply"
	"golang.org/x/sys/unix"
)

const (
	setupBootstrapIssueProofSinkFD = 5
	setupBootstrapIssueProofMode   = 0o600
)

type linuxSetupBootstrapIssueRunner struct {
	identity       func() (setupProcessIdentity, bool)
	authority      func(setup.InstallationDocument) (*os.File, bool)
	runChild       func(context.Context, setupProcessIdentity, *os.File, *os.File, *os.File) ([]byte, error)
	runRotateChild func(context.Context, setupProcessIdentity, *os.File, *os.File, *os.File) ([]byte, error)
	runVerifyChild func(context.Context, setupProcessIdentity, *os.File, *os.File, *os.File) ([]byte, error)
}

func newSetupBootstrapIssueRunner() setupBootstrapIssueRunner {
	return linuxSetupBootstrapIssueRunner{
		identity:       lookupSetupDatabaseServiceIdentity,
		authority:      openSetupDatabaseInitializeAuthority,
		runChild:       runSetupBootstrapIssueChild,
		runRotateChild: runSetupBootstrapRotateChild,
		runVerifyChild: runSetupBootstrapVerifyChild,
	}
}

func (runner linuxSetupBootstrapIssueRunner) RotateBootstrapProof(
	ctx context.Context,
	document setup.InstallationDocument,
	candidate *os.File,
	proofSink *os.File,
) (setupapply.BootstrapProofIssueResult, error) {
	if ctx == nil || ctx.Err() != nil || runner.identity == nil || runner.authority == nil || runner.runRotateChild == nil || candidate == nil || proofSink == nil ||
		!validSetupDatabaseInitializeDocument(document) {
		return setupapply.BootstrapProofIssueResult{}, errSetupBootstrapIssueUnavailable
	}
	identity, ok := runner.identity()
	if !ok || identity.uid == 0 || identity.gid == 0 {
		return setupapply.BootstrapProofIssueResult{}, errSetupBootstrapIssueUnavailable
	}
	authority, authorityOK := runner.authority(document)
	if !authorityOK || authority == nil {
		return setupapply.BootstrapProofIssueResult{}, errSetupBootstrapIssueUnavailable
	}
	defer authority.Close() //nolint:errcheck
	childContext, cancel := context.WithTimeout(ctx, setupBootstrapIssueTimeout)
	defer cancel()
	output, err := runner.runRotateChild(childContext, identity, authority, candidate, proofSink)
	if err != nil {
		return setupapply.BootstrapProofIssueResult{}, errSetupBootstrapIssueUnavailable
	}
	dto, ok := decodeSetupBootstrapIssueDTO(output)
	if !ok {
		return setupapply.BootstrapProofIssueResult{}, errSetupBootstrapIssueUnavailable
	}
	return setupapply.BootstrapProofIssueResult{Status: setupapply.BootstrapProofIssueStatus(dto.Status)}, nil
}

func (runner linuxSetupBootstrapIssueRunner) VerifyBootstrapProof(
	ctx context.Context,
	document setup.InstallationDocument,
	candidate *os.File,
	proof *os.File,
) (setupapply.BootstrapProofVerificationResult, error) {
	if ctx == nil || ctx.Err() != nil || runner.identity == nil || runner.authority == nil || runner.runVerifyChild == nil || candidate == nil || proof == nil ||
		!validSetupDatabaseInitializeDocument(document) {
		return setupapply.BootstrapProofVerificationResult{}, errSetupBootstrapIssueUnavailable
	}
	identity, ok := runner.identity()
	if !ok || identity.uid == 0 || identity.gid == 0 {
		return setupapply.BootstrapProofVerificationResult{}, errSetupBootstrapIssueUnavailable
	}
	authority, authorityOK := runner.authority(document)
	if !authorityOK || authority == nil {
		return setupapply.BootstrapProofVerificationResult{}, errSetupBootstrapIssueUnavailable
	}
	defer authority.Close() //nolint:errcheck
	childContext, cancel := context.WithTimeout(ctx, setupBootstrapIssueTimeout)
	defer cancel()
	output, err := runner.runVerifyChild(childContext, identity, authority, candidate, proof)
	if err != nil {
		return setupapply.BootstrapProofVerificationResult{}, errSetupBootstrapIssueUnavailable
	}
	dto, ok := decodeSetupBootstrapVerifyDTO(output)
	if !ok {
		return setupapply.BootstrapProofVerificationResult{}, errSetupBootstrapIssueUnavailable
	}
	return setupapply.BootstrapProofVerificationResult{Status: setupapply.BootstrapProofVerificationStatus(dto.Status)}, nil
}

func (runner linuxSetupBootstrapIssueRunner) IssueBootstrapProof(
	ctx context.Context,
	document setup.InstallationDocument,
	candidate *os.File,
	proofSink *os.File,
) (setupapply.BootstrapProofIssueResult, error) {
	if ctx == nil || ctx.Err() != nil || runner.identity == nil || runner.authority == nil || runner.runChild == nil || candidate == nil || proofSink == nil ||
		!validSetupDatabaseInitializeDocument(document) {
		return setupapply.BootstrapProofIssueResult{}, errSetupBootstrapIssueUnavailable
	}
	identity, ok := runner.identity()
	if !ok || identity.uid == 0 || identity.gid == 0 {
		return setupapply.BootstrapProofIssueResult{}, errSetupBootstrapIssueUnavailable
	}
	authority, authorityOK := runner.authority(document)
	if !authorityOK || authority == nil {
		return setupapply.BootstrapProofIssueResult{}, errSetupBootstrapIssueUnavailable
	}
	defer authority.Close() //nolint:errcheck
	childContext, cancel := context.WithTimeout(ctx, setupBootstrapIssueTimeout)
	defer cancel()
	output, err := runner.runChild(childContext, identity, authority, candidate, proofSink)
	if err != nil {
		return setupapply.BootstrapProofIssueResult{}, errSetupBootstrapIssueUnavailable
	}
	dto, ok := decodeSetupBootstrapIssueDTO(output)
	if !ok {
		return setupapply.BootstrapProofIssueResult{}, errSetupBootstrapIssueUnavailable
	}
	return setupapply.BootstrapProofIssueResult{Status: setupapply.BootstrapProofIssueStatus(dto.Status)}, nil
}

func runSetupBootstrapIssuePlatform(args []string, stdout io.Writer, _ io.Writer) error {
	return runSetupBootstrapIssueWithDependencies(
		args,
		stdout,
		runningAsSetupDatabaseServiceIdentity,
		loadSetupDatabaseInitializeAuthority,
		loadSetupDatabaseInitializeCandidate,
		loadSetupBootstrapIssueProofSink,
		func(ctx context.Context, document setup.InstallationDocument, proofSink int) (setupBootstrapIssueDTO, error) {
			return initializeSetupBootstrapIssueWithDependencies(ctx, document, proofSink, newSetupBootstrapIssueDependencies())
		},
	)
}

func runSetupBootstrapRotatePlatform(args []string, stdout io.Writer, _ io.Writer) error {
	return runSetupBootstrapIssueWithDependencies(
		args,
		stdout,
		runningAsSetupDatabaseServiceIdentity,
		loadSetupDatabaseInitializeAuthority,
		loadSetupDatabaseInitializeCandidate,
		loadSetupBootstrapIssueProofSink,
		func(ctx context.Context, document setup.InstallationDocument, proofSink int) (setupBootstrapIssueDTO, error) {
			return initializeSetupBootstrapRotateWithDependencies(ctx, document, proofSink, newSetupBootstrapIssueDependencies())
		},
	)
}

func runSetupBootstrapVerifyPlatform(args []string, stdout io.Writer, _ io.Writer) error {
	return runSetupBootstrapVerifyWithDependencies(
		args,
		stdout,
		runningAsSetupDatabaseServiceIdentity,
		loadSetupDatabaseInitializeAuthority,
		loadSetupDatabaseInitializeCandidate,
		loadSetupBootstrapVerifyProof,
		func(ctx context.Context, document setup.InstallationDocument, proof int) (setupBootstrapVerifyDTO, error) {
			return initializeSetupBootstrapVerifyWithDependencies(ctx, document, proof, newSetupBootstrapIssueDependencies())
		},
	)
}

func runSetupBootstrapIssueChild(ctx context.Context, identity setupProcessIdentity, authority, candidate, proofSink *os.File) ([]byte, error) {
	command, stdout, stderr, err := newSetupBootstrapIssueCommand(ctx, identity, authority, candidate, proofSink)
	if err != nil {
		return nil, errSetupBootstrapIssueUnavailable
	}
	if err := command.Run(); err != nil || ctx.Err() != nil || stdout.Truncated() || stderr.Truncated() {
		return nil, errSetupBootstrapIssueUnavailable
	}
	return stdout.Bytes(), nil
}

func runSetupBootstrapRotateChild(ctx context.Context, identity setupProcessIdentity, authority, candidate, proofSink *os.File) ([]byte, error) {
	command, stdout, stderr, err := newSetupBootstrapRotateCommand(ctx, identity, authority, candidate, proofSink)
	if err != nil {
		return nil, errSetupBootstrapIssueUnavailable
	}
	if err := command.Run(); err != nil || ctx.Err() != nil || stdout.Truncated() || stderr.Truncated() {
		return nil, errSetupBootstrapIssueUnavailable
	}
	return stdout.Bytes(), nil
}

func runSetupBootstrapVerifyChild(ctx context.Context, identity setupProcessIdentity, authority, candidate, proof *os.File) ([]byte, error) {
	command, stdout, stderr, err := newSetupBootstrapVerifyCommand(ctx, identity, authority, candidate, proof)
	if err != nil {
		return nil, errSetupBootstrapIssueUnavailable
	}
	if err := command.Run(); err != nil || ctx.Err() != nil || stdout.Truncated() || stderr.Truncated() {
		return nil, errSetupBootstrapIssueUnavailable
	}
	return stdout.Bytes(), nil
}

func newSetupBootstrapIssueCommand(
	ctx context.Context,
	identity setupProcessIdentity,
	authority *os.File,
	candidate *os.File,
	proofSink *os.File,
) (*exec.Cmd, *setupDatabaseInitializeBoundedOutput, *setupDatabaseInitializeBoundedOutput, error) {
	if ctx == nil || identity.uid == 0 || identity.gid == 0 || authority == nil || candidate == nil || proofSink == nil {
		return nil, nil, nil, errSetupBootstrapIssueUnavailable
	}
	stdout := newSetupDatabaseInitializeBoundedOutput(maxSetupBootstrapIssueDTO)
	stderr := newSetupDatabaseInitializeBoundedOutput(maxSetupBootstrapIssueDTO)
	command := exec.CommandContext(ctx, setupDatabaseInitializeCandidateExecutablePath, "setup", "bootstrap-issue")
	command.Dir = "/"
	command.Env = []string{"LC_ALL=C", "LANG=C"}
	command.ExtraFiles = []*os.File{authority, candidate, proofSink}
	command.Stdout = stdout
	command.Stderr = stderr
	command.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{
		Uid: identity.uid, Gid: identity.gid, Groups: []uint32{},
	}}
	return command, stdout, stderr, nil
}

func newSetupBootstrapRotateCommand(
	ctx context.Context,
	identity setupProcessIdentity,
	authority *os.File,
	candidate *os.File,
	proofSink *os.File,
) (*exec.Cmd, *setupDatabaseInitializeBoundedOutput, *setupDatabaseInitializeBoundedOutput, error) {
	if ctx == nil || identity.uid == 0 || identity.gid == 0 || authority == nil || candidate == nil || proofSink == nil {
		return nil, nil, nil, errSetupBootstrapIssueUnavailable
	}
	stdout := newSetupDatabaseInitializeBoundedOutput(maxSetupBootstrapIssueDTO)
	stderr := newSetupDatabaseInitializeBoundedOutput(maxSetupBootstrapIssueDTO)
	command := exec.CommandContext(ctx, setupDatabaseInitializeCandidateExecutablePath, "setup", "bootstrap-rotate")
	command.Dir = "/"
	command.Env = []string{"LC_ALL=C", "LANG=C"}
	command.ExtraFiles = []*os.File{authority, candidate, proofSink}
	command.Stdout = stdout
	command.Stderr = stderr
	command.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{
		Uid: identity.uid, Gid: identity.gid, Groups: []uint32{},
	}}
	return command, stdout, stderr, nil
}

func newSetupBootstrapVerifyCommand(
	ctx context.Context,
	identity setupProcessIdentity,
	authority *os.File,
	candidate *os.File,
	proof *os.File,
) (*exec.Cmd, *setupDatabaseInitializeBoundedOutput, *setupDatabaseInitializeBoundedOutput, error) {
	if ctx == nil || identity.uid == 0 || identity.gid == 0 || authority == nil || candidate == nil || proof == nil {
		return nil, nil, nil, errSetupBootstrapIssueUnavailable
	}
	stdout := newSetupDatabaseInitializeBoundedOutput(maxSetupBootstrapIssueDTO)
	stderr := newSetupDatabaseInitializeBoundedOutput(maxSetupBootstrapIssueDTO)
	command := exec.CommandContext(ctx, setupDatabaseInitializeCandidateExecutablePath, "setup", "bootstrap-verify")
	command.Dir = "/"
	command.Env = []string{"LC_ALL=C", "LANG=C"}
	command.ExtraFiles = []*os.File{authority, candidate, proof}
	command.Stdout = stdout
	command.Stderr = stderr
	command.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{
		Uid: identity.uid, Gid: identity.gid, Groups: []uint32{},
	}}
	return command, stdout, stderr, nil
}

func loadSetupBootstrapIssueProofSink() (int, bool) {
	return loadSetupBootstrapIssueProofSinkFromFD(setupBootstrapIssueProofSinkFD, setupDatabaseInitializeAuthorityOwner{})
}

func loadSetupBootstrapIssueProofSinkFromFD(fd int, expected setupDatabaseInitializeAuthorityOwner) (int, bool) {
	if fd < 0 {
		return -1, false
	}
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	if err != nil || flags&unix.O_PATH != 0 || flags&unix.O_ACCMODE == unix.O_RDONLY || flags&unix.O_APPEND != 0 {
		return -1, false
	}
	var before unix.Stat_t
	if err := unix.Fstat(fd, &before); err != nil || !validSetupBootstrapIssueProofSinkStat(before, expected) {
		return -1, false
	}
	if _, err := unix.Seek(fd, 0, io.SeekStart); err != nil {
		return -1, false
	}
	var after unix.Stat_t
	if err := unix.Fstat(fd, &after); err != nil || !sameSetupDatabaseInitializeUnixFileVersion(before, after) {
		return -1, false
	}
	return fd, true
}

func loadSetupBootstrapVerifyProof() (int, bool) {
	return loadSetupBootstrapVerifyProofFromFD(setupBootstrapIssueProofSinkFD, setupDatabaseInitializeAuthorityOwner{})
}

func loadSetupBootstrapVerifyProofFromFD(fd int, expected setupDatabaseInitializeAuthorityOwner) (int, bool) {
	if fd < 0 {
		return -1, false
	}
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	if err != nil || flags&unix.O_PATH != 0 || flags&unix.O_ACCMODE == unix.O_WRONLY {
		return -1, false
	}
	var before unix.Stat_t
	if err := unix.Fstat(fd, &before); err != nil || !validSetupBootstrapVerifyProofStat(before, expected) {
		return -1, false
	}
	if _, err := unix.Seek(fd, 0, io.SeekStart); err != nil {
		return -1, false
	}
	var after unix.Stat_t
	if err := unix.Fstat(fd, &after); err != nil || !sameSetupDatabaseInitializeUnixFileVersion(before, after) {
		return -1, false
	}
	return fd, true
}

func validSetupBootstrapIssueProofSinkStat(stat unix.Stat_t, expected setupDatabaseInitializeAuthorityOwner) bool {
	return uint32(stat.Mode)&unix.S_IFMT == unix.S_IFREG && int(stat.Uid) == expected.uid && int(stat.Gid) == expected.gid &&
		uint32(stat.Mode&0o7777) == setupBootstrapIssueProofMode && stat.Ino != 0 && stat.Size == 0
}

func validSetupBootstrapVerifyProofStat(stat unix.Stat_t, expected setupDatabaseInitializeAuthorityOwner) bool {
	return uint32(stat.Mode)&unix.S_IFMT == unix.S_IFREG && int(stat.Uid) == expected.uid && int(stat.Gid) == expected.gid &&
		uint32(stat.Mode&0o7777) == setupBootstrapIssueProofMode && stat.Ino != 0 && stat.Size == setupBootstrapIssueProofBytes
}

func readSetupBootstrapVerifyProof(fd int) ([]byte, error) {
	if fd < 0 {
		return nil, errSetupBootstrapIssueUnavailable
	}
	var before unix.Stat_t
	if err := unix.Fstat(fd, &before); err != nil || !validSetupBootstrapVerifyProofStat(before, setupDatabaseInitializeAuthorityOwner{}) {
		return nil, errSetupBootstrapIssueUnavailable
	}
	if _, err := unix.Seek(fd, 0, io.SeekStart); err != nil {
		return nil, errSetupBootstrapIssueUnavailable
	}
	duplicate, err := unix.Dup(fd)
	if err != nil {
		return nil, errSetupBootstrapIssueUnavailable
	}
	reader := os.NewFile(uintptr(duplicate), "carlina-bootstrap-proof-verify-read")
	if reader == nil {
		_ = unix.Close(duplicate)
		return nil, errSetupBootstrapIssueUnavailable
	}
	proof, err := io.ReadAll(io.LimitReader(reader, setupBootstrapIssueProofBytes+1))
	if closeErr := reader.Close(); closeErr != nil && err == nil {
		err = closeErr
	}
	if err != nil || !validSetupBootstrapIssueProof(proof) {
		clearSetupBootstrapIssueBytes(proof)
		return nil, errSetupBootstrapIssueUnavailable
	}
	var after unix.Stat_t
	if err := unix.Fstat(fd, &after); err != nil || !sameSetupDatabaseInitializeUnixFileVersion(before, after) {
		clearSetupBootstrapIssueBytes(proof)
		return nil, errSetupBootstrapIssueUnavailable
	}
	return proof, nil
}

func writeSetupBootstrapIssueProof(fd int, proof []byte) error {
	if fd < 0 || !validSetupBootstrapIssueProof(proof) {
		return errSetupBootstrapIssueUnavailable
	}
	var before unix.Stat_t
	if err := unix.Fstat(fd, &before); err != nil || !validSetupBootstrapIssueProofSinkStat(before, setupDatabaseInitializeAuthorityOwner{}) {
		return errSetupBootstrapIssueUnavailable
	}
	if _, err := unix.Seek(fd, 0, io.SeekStart); err != nil {
		return errSetupBootstrapIssueUnavailable
	}
	remaining := proof
	for len(remaining) > 0 {
		written, err := unix.Write(fd, remaining)
		if err != nil || written <= 0 {
			return errSetupBootstrapIssueUnavailable
		}
		remaining = remaining[written:]
	}
	if err := unix.Fsync(fd); err != nil {
		return errSetupBootstrapIssueUnavailable
	}
	var after unix.Stat_t
	if err := unix.Fstat(fd, &after); err != nil || !validSetupBootstrapIssueProofSinkWrittenStat(before, after) {
		return errSetupBootstrapIssueUnavailable
	}
	return nil
}

func validSetupBootstrapIssueProofSinkWrittenStat(before, after unix.Stat_t) bool {
	return uint32(after.Mode)&unix.S_IFMT == unix.S_IFREG && uint32(after.Mode&0o7777) == setupBootstrapIssueProofMode &&
		after.Uid == before.Uid && after.Gid == before.Gid && after.Dev == before.Dev && after.Ino == before.Ino && after.Size == setupBootstrapIssueProofBytes
}
