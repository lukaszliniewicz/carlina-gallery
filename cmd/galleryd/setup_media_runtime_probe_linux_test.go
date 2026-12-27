//go:build linux

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"reflect"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupcheck"
)

func TestLinuxSetupMediaRuntimeProbeRunnerUsesProtectedAuthorityAndStrictChildDTO(t *testing.T) {
	document, _ := setupCredentialAuthorityProbeFixture(t)
	authority, err := os.CreateTemp(t.TempDir(), "authority")
	if err != nil {
		t.Fatal(err)
	}
	defer authority.Close() //nolint:errcheck
	runner := linuxSetupMediaRuntimeProbeRunner{
		executable: func() (string, error) { return "/opt/carlina-gallery/current/galleryd", nil },
		identity:   func() (setupProcessIdentity, bool) { return setupProcessIdentity{uid: 1001, gid: 1002}, true },
		authority: func(got setup.InstallationDocument) (*os.File, bool) {
			if !reflect.DeepEqual(got, document) {
				t.Fatal("media runtime probe received changed authority")
			}
			return authority, true
		},
		runChild: func(_ context.Context, executable string, identity setupProcessIdentity, got *os.File) ([]byte, error) {
			if executable != "/opt/carlina-gallery/current/galleryd" || identity.uid != 1001 || identity.gid != 1002 || got != authority {
				t.Fatal("media runtime probe supplied uncontrolled child attributes")
			}
			return []byte(`{"version":1,"status":"inactive"}`), nil
		},
	}
	if got := runner.probe(context.Background(), document); got != setupcheck.MediaRuntimeAuthorityInactive {
		t.Fatalf("probe state = %q", got)
	}

	for _, test := range []struct {
		name       string
		executable func() (string, error)
		identity   func() (setupProcessIdentity, bool)
		authority  func(setup.InstallationDocument) (*os.File, bool)
		runChild   func(context.Context, string, setupProcessIdentity, *os.File) ([]byte, error)
	}{
		{name: "bad executable", executable: func() (string, error) { return "relative", nil }, identity: runner.identity, authority: runner.authority, runChild: runner.runChild},
		{name: "zero identity", executable: runner.executable, identity: func() (setupProcessIdentity, bool) { return setupProcessIdentity{}, true }, authority: runner.authority, runChild: runner.runChild},
		{name: "authority unavailable", executable: runner.executable, identity: runner.identity, authority: func(setup.InstallationDocument) (*os.File, bool) { return nil, false }, runChild: runner.runChild},
		{name: "child error", executable: runner.executable, identity: runner.identity, authority: runner.authority, runChild: func(context.Context, string, setupProcessIdentity, *os.File) ([]byte, error) {
			return nil, errors.New("private child error")
		}},
		{name: "malformed dto", executable: runner.executable, identity: runner.identity, authority: runner.authority, runChild: func(context.Context, string, setupProcessIdentity, *os.File) ([]byte, error) {
			return []byte(`{"version":1,"status":"private"}`), nil
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			invalid := linuxSetupMediaRuntimeProbeRunner{executable: test.executable, identity: test.identity, authority: test.authority, runChild: test.runChild}
			if got := invalid.probe(context.Background(), document); got != setupcheck.MediaRuntimeAuthorityBlocked {
				t.Fatalf("invalid probe state = %q", got)
			}
		})
	}
}

func TestSetupMediaRuntimeProbeChildCommandIsFixedAndBounded(t *testing.T) {
	authority, err := os.CreateTemp(t.TempDir(), "authority")
	if err != nil {
		t.Fatal(err)
	}
	defer authority.Close() //nolint:errcheck
	identity := setupProcessIdentity{uid: 1001, gid: 1002}
	command, stdout, stderr, err := newSetupMediaRuntimeProbeCommand(context.Background(), "/opt/carlina-gallery/current/galleryd", identity, authority)
	if err != nil {
		t.Fatal(err)
	}
	if command.Path != "/opt/carlina-gallery/current/galleryd" || !reflect.DeepEqual(command.Args, []string{"/opt/carlina-gallery/current/galleryd", "setup", "media-runtime-probe"}) ||
		command.Dir != "/" || !reflect.DeepEqual(command.Env, []string{"LC_ALL=C", "LANG=C"}) || len(command.ExtraFiles) != 1 || command.ExtraFiles[0] != authority {
		t.Fatalf("media probe command path=%q args=%q dir=%q env=%q fds=%#v", command.Path, command.Args, command.Dir, command.Env, command.ExtraFiles)
	}
	if command.SysProcAttr == nil || command.SysProcAttr.Credential == nil || command.SysProcAttr.Credential.Uid != identity.uid || command.SysProcAttr.Credential.Gid != identity.gid || len(command.SysProcAttr.Credential.Groups) != 0 {
		t.Fatal("media probe command did not use fixed service identity")
	}
	if _, err := stdout.Write(bytes.Repeat([]byte("x"), maxSetupMediaRuntimeProbeDTO+1)); err != nil || !stdout.Truncated() {
		t.Fatalf("media probe stdout limit truncated=%t err=%v", stdout.Truncated(), err)
	}
	if _, err := stderr.Write(bytes.Repeat([]byte("x"), maxSetupMediaRuntimeProbeDTO+1)); err != nil || !stderr.Truncated() {
		t.Fatalf("media probe stderr limit truncated=%t err=%v", stderr.Truncated(), err)
	}
}

func TestSetupMediaRuntimeProbeRejectsWrongIdentity(t *testing.T) {
	if runningAsSetupDatabaseServiceIdentity() {
		t.Skip("test process is the fixed service identity")
	}
	var stdout bytes.Buffer
	err := runSetupMediaRuntimeProbePlatform(nil, &stdout, &bytes.Buffer{})
	if !errors.Is(err, errSetupMediaRuntimeProbeUnavailable) || stdout.Len() != 0 {
		t.Fatalf("wrong-identity media probe error=%v stdout=%q", err, stdout.String())
	}
}
