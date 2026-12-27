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

func TestLinuxSetupCredentialAuthorityProbeRunnerUsesOnlyStrictChildDTO(t *testing.T) {
	document, _ := setupCredentialAuthorityProbeFixture(t)
	authority, err := os.CreateTemp(t.TempDir(), "authority")
	if err != nil {
		t.Fatal(err)
	}
	defer authority.Close() //nolint:errcheck
	runner := linuxSetupCredentialAuthorityProbeRunner{
		executable: func() (string, error) { return "/opt/carlina-gallery/current/galleryd", nil },
		identity:   func() (setupProcessIdentity, bool) { return setupProcessIdentity{uid: 1001, gid: 1001}, true },
		authority: func(got setup.InstallationDocument) (*os.File, bool) {
			if !reflect.DeepEqual(got, document) {
				t.Fatal("runner supplied changed authority")
			}
			return authority, true
		},
		runChild: func(_ context.Context, executable string, identity setupProcessIdentity, gotAuthority *os.File) ([]byte, error) {
			if executable != "/opt/carlina-gallery/current/galleryd" || identity.uid != 1001 || identity.gid != 1001 || gotAuthority != authority {
				t.Fatal("runner supplied uncontrolled child attributes")
			}
			return []byte(`{"version":1,"status":"pass"}`), nil
		},
	}
	if got := runner.probe(context.Background(), document); got != setupcheck.StatusPass {
		t.Fatalf("probe status = %s", got)
	}
	for _, invalid := range []linuxSetupCredentialAuthorityProbeRunner{
		{
			executable: func() (string, error) { return "/opt/carlina-gallery/current/galleryd", nil },
			identity:   func() (setupProcessIdentity, bool) { return setupProcessIdentity{}, true },
			authority: func(setup.InstallationDocument) (*os.File, bool) {
				t.Fatal("authority opened for zero identity")
				return nil, false
			},
		},
		{
			executable: func() (string, error) { return "/opt/carlina-gallery/current/galleryd", nil },
			identity:   func() (setupProcessIdentity, bool) { return setupProcessIdentity{uid: 1001, gid: 1001}, true },
			authority:  func(setup.InstallationDocument) (*os.File, bool) { return authority, true },
			runChild: func(context.Context, string, setupProcessIdentity, *os.File) ([]byte, error) {
				return []byte(`{"version":1,"status":"private"}`), nil
			},
		},
		{
			executable: func() (string, error) { return "/opt/carlina-gallery/current/galleryd", nil },
			identity:   func() (setupProcessIdentity, bool) { return setupProcessIdentity{uid: 1001, gid: 1001}, true },
			authority:  func(setup.InstallationDocument) (*os.File, bool) { return authority, true },
			runChild: func(context.Context, string, setupProcessIdentity, *os.File) ([]byte, error) {
				return nil, errors.New("private child failure")
			},
		},
	} {
		if got := invalid.probe(context.Background(), document); got != setupcheck.StatusBlocked {
			t.Fatalf("invalid runner status = %s", got)
		}
	}
}

func TestSetupCredentialAuthorityProbeChildCommandIsFixedAndBounded(t *testing.T) {
	authority, err := os.CreateTemp(t.TempDir(), "authority")
	if err != nil {
		t.Fatal(err)
	}
	defer authority.Close() //nolint:errcheck
	identity := setupProcessIdentity{uid: 1001, gid: 1002}
	command, stdout, stderr, err := newSetupCredentialAuthorityProbeCommand(context.Background(), "/opt/carlina-gallery/current/galleryd", identity, authority)
	if err != nil {
		t.Fatal(err)
	}
	if command.Path != "/opt/carlina-gallery/current/galleryd" || !reflect.DeepEqual(command.Args, []string{"/opt/carlina-gallery/current/galleryd", "setup", "credential-authority-probe"}) ||
		command.Dir != "/" || !reflect.DeepEqual(command.Env, []string{"LC_ALL=C", "LANG=C"}) || len(command.ExtraFiles) != 1 || command.ExtraFiles[0] != authority {
		t.Fatalf("protected command shape path=%q args=%q env=%q fds=%#v", command.Path, command.Args, command.Env, command.ExtraFiles)
	}
	if command.SysProcAttr == nil || command.SysProcAttr.Credential == nil || command.SysProcAttr.Credential.Uid != identity.uid ||
		command.SysProcAttr.Credential.Gid != identity.gid || len(command.SysProcAttr.Credential.Groups) != 0 {
		t.Fatal("command did not use fixed service identity")
	}
	if _, err := stdout.Write(bytes.Repeat([]byte("x"), maxSetupCredentialAuthorityProbeDTO+1)); err != nil || !stdout.Truncated() {
		t.Fatalf("child stdout limit truncated=%t err=%v", stdout.Truncated(), err)
	}
	if _, err := stderr.Write(bytes.Repeat([]byte("x"), maxSetupCredentialAuthorityProbeDTO+1)); err != nil || !stderr.Truncated() {
		t.Fatalf("child stderr limit truncated=%t err=%v", stderr.Truncated(), err)
	}
}

func TestSetupCredentialAuthorityProbeRejectsWrongOSIdentity(t *testing.T) {
	if runningAsSetupDatabaseServiceIdentity() {
		t.Skip("test process is the fixed service identity")
	}
	var stdout bytes.Buffer
	err := runSetupCredentialAuthorityProbe(nil, &stdout, &bytes.Buffer{})
	if !errors.Is(err, errSetupCredentialAuthorityProbeUnavailable) || stdout.Len() != 0 {
		t.Fatalf("wrong-identity probe = %v, stdout=%q", err, stdout.String())
	}
}
