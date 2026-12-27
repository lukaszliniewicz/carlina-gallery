//go:build linux

package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupcheck"
)

type linuxSetupMediaRuntimeProbeRunner struct {
	executable func() (string, error)
	identity   func() (setupProcessIdentity, bool)
	authority  func(setup.InstallationDocument) (*os.File, bool)
	runChild   func(context.Context, string, setupProcessIdentity, *os.File) ([]byte, error)
}

func newSetupMediaRuntimeProbeRunner() setupMediaRuntimeProbeRunner {
	return linuxSetupMediaRuntimeProbeRunner{
		executable: os.Executable,
		identity:   lookupSetupDatabaseServiceIdentity,
		authority:  openSetupDatabaseInitializeAuthority,
		runChild:   runSetupMediaRuntimeProbeChild,
	}
}

func (runner linuxSetupMediaRuntimeProbeRunner) probe(ctx context.Context, document setup.InstallationDocument) setupcheck.MediaRuntimeAuthorityState {
	if ctx == nil || ctx.Err() != nil || runner.executable == nil || runner.identity == nil || runner.authority == nil || runner.runChild == nil ||
		!validSetupDatabaseInitializeDocument(document) {
		return setupcheck.MediaRuntimeAuthorityBlocked
	}
	executable, err := runner.executable()
	if err != nil || !filepath.IsAbs(executable) || filepath.Clean(executable) != executable {
		return setupcheck.MediaRuntimeAuthorityBlocked
	}
	identity, ok := runner.identity()
	if !ok || identity.uid == 0 || identity.gid == 0 {
		return setupcheck.MediaRuntimeAuthorityBlocked
	}
	authority, ok := runner.authority(document)
	if !ok || authority == nil {
		return setupcheck.MediaRuntimeAuthorityBlocked
	}
	defer authority.Close() //nolint:errcheck
	output, err := runner.runChild(ctx, executable, identity, authority)
	if err != nil {
		return setupcheck.MediaRuntimeAuthorityBlocked
	}
	state, ok := decodeSetupMediaRuntimeProbeDTO(output)
	if !ok {
		return setupcheck.MediaRuntimeAuthorityBlocked
	}
	return state
}

func runSetupMediaRuntimeProbePlatform(args []string, stdout io.Writer, _ io.Writer) error {
	return runSetupMediaRuntimeProbeWithDependencies(
		args,
		stdout,
		runningAsSetupDatabaseServiceIdentity,
		loadSetupDatabaseInitializeAuthority,
		inspectSetupMediaRuntime,
	)
}

func runSetupMediaRuntimeProbeChild(ctx context.Context, executable string, identity setupProcessIdentity, authority *os.File) ([]byte, error) {
	command, stdout, stderr, err := newSetupMediaRuntimeProbeCommand(ctx, executable, identity, authority)
	if err != nil {
		return nil, errSetupMediaRuntimeProbeUnavailable
	}
	if err := command.Run(); err != nil || ctx.Err() != nil || stdout.Truncated() || stderr.Truncated() {
		return nil, errSetupMediaRuntimeProbeUnavailable
	}
	return stdout.Bytes(), nil
}

func newSetupMediaRuntimeProbeCommand(ctx context.Context, executable string, identity setupProcessIdentity, authority *os.File) (*exec.Cmd, *setupProbeBoundedOutput, *setupProbeBoundedOutput, error) {
	if ctx == nil || !filepath.IsAbs(executable) || filepath.Clean(executable) != executable || identity.uid == 0 || identity.gid == 0 || authority == nil {
		return nil, nil, nil, errors.New("media runtime probe unavailable")
	}
	stdout := newSetupProbeBoundedOutput(maxSetupMediaRuntimeProbeDTO)
	stderr := newSetupProbeBoundedOutput(maxSetupMediaRuntimeProbeDTO)
	command := exec.CommandContext(ctx, executable, "setup", "media-runtime-probe")
	command.Dir = "/"
	command.Env = []string{"LC_ALL=C", "LANG=C"}
	command.ExtraFiles = []*os.File{authority}
	command.Stdout = stdout
	command.Stderr = stderr
	command.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: identity.uid, Gid: identity.gid, Groups: []uint32{}}}
	return command, stdout, stderr, nil
}
