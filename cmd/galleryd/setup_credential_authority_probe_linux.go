//go:build linux

package main

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupcheck"
)

type linuxSetupCredentialAuthorityProbeRunner struct {
	executable func() (string, error)
	identity   func() (setupProcessIdentity, bool)
	authority  func(setup.InstallationDocument) (*os.File, bool)
	runChild   func(context.Context, string, setupProcessIdentity, *os.File) ([]byte, error)
}

func newSetupCredentialAuthorityProbeRunner() setupCredentialAuthorityProbeRunner {
	return linuxSetupCredentialAuthorityProbeRunner{
		executable: os.Executable,
		identity:   lookupSetupDatabaseServiceIdentity,
		authority:  openSetupDatabaseInitializeAuthority,
		runChild:   runSetupCredentialAuthorityProbeChild,
	}
}

func (runner linuxSetupCredentialAuthorityProbeRunner) probe(ctx context.Context, document setup.InstallationDocument) setupcheck.Status {
	if ctx == nil || ctx.Err() != nil || runner.executable == nil || runner.identity == nil || runner.authority == nil || runner.runChild == nil ||
		!validSetupDatabaseInitializeDocument(document) {
		return setupcheck.StatusBlocked
	}
	executable, err := runner.executable()
	if err != nil || !filepath.IsAbs(executable) || filepath.Clean(executable) != executable {
		return setupcheck.StatusBlocked
	}
	identity, ok := runner.identity()
	if !ok || identity.uid == 0 || identity.gid == 0 {
		return setupcheck.StatusBlocked
	}
	authority, ok := runner.authority(document)
	if !ok || authority == nil {
		return setupcheck.StatusBlocked
	}
	defer authority.Close() //nolint:errcheck
	childContext, cancel := context.WithTimeout(ctx, setupCredentialAuthorityProbeTimeout)
	defer cancel()
	output, err := runner.runChild(childContext, executable, identity, authority)
	if err != nil {
		return setupcheck.StatusBlocked
	}
	status, ok := decodeSetupCredentialAuthorityProbeDTO(output)
	if !ok {
		return setupcheck.StatusBlocked
	}
	return status
}

func runSetupCredentialAuthorityProbePlatform(args []string, stdout io.Writer, _ io.Writer) error {
	return runSetupCredentialAuthorityProbeWithDependencies(
		args,
		stdout,
		runningAsSetupDatabaseServiceIdentity,
		loadSetupDatabaseInitializeAuthority,
		inspectSetupCredentialAuthority,
	)
}

func runSetupCredentialAuthorityProbeChild(ctx context.Context, executable string, identity setupProcessIdentity, authority *os.File) ([]byte, error) {
	command, stdout, stderr, err := newSetupCredentialAuthorityProbeCommand(ctx, executable, identity, authority)
	if err != nil {
		return nil, errSetupCredentialAuthorityProbeUnavailable
	}
	if err := command.Run(); err != nil || ctx.Err() != nil || stdout.Truncated() || stderr.Truncated() {
		return nil, errSetupCredentialAuthorityProbeUnavailable
	}
	return stdout.Bytes(), nil
}

func newSetupCredentialAuthorityProbeCommand(ctx context.Context, executable string, identity setupProcessIdentity, authority *os.File) (*exec.Cmd, *setupDatabaseInitializeBoundedOutput, *setupDatabaseInitializeBoundedOutput, error) {
	if ctx == nil || !filepath.IsAbs(executable) || filepath.Clean(executable) != executable || identity.uid == 0 || identity.gid == 0 || authority == nil {
		return nil, nil, nil, errSetupCredentialAuthorityProbeUnavailable
	}
	stdout := newSetupDatabaseInitializeBoundedOutput(maxSetupCredentialAuthorityProbeDTO)
	stderr := newSetupDatabaseInitializeBoundedOutput(maxSetupCredentialAuthorityProbeDTO)
	command := exec.CommandContext(ctx, executable, "setup", "credential-authority-probe")
	command.Dir = "/"
	command.Env = []string{"LC_ALL=C", "LANG=C"}
	command.ExtraFiles = []*os.File{authority}
	command.Stdout = stdout
	command.Stderr = stderr
	command.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{
		Uid: identity.uid, Gid: identity.gid, Groups: []uint32{},
	}}
	return command, stdout, stderr, nil
}
