//go:build linux

package main

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setupcheck"
)

func TestLinuxSetupDatabaseProbeRunnerUsesOnlyStrictChildDTO(t *testing.T) {
	valid := []byte(`{"version":1,"topology":"pass","capabilities":"fail","schema":"blocked"}`)
	runner := linuxSetupDatabaseProbeRunner{
		executable: func() (string, error) { return "/opt/carlina-gallery/current/galleryd", nil },
		identity:   func() (setupProcessIdentity, bool) { return setupProcessIdentity{uid: 1001, gid: 1001}, true },
		runChild: func(_ context.Context, executable string, identity setupProcessIdentity) ([]byte, error) {
			if executable != "/opt/carlina-gallery/current/galleryd" || identity.uid != 1001 || identity.gid != 1001 {
				t.Fatal("runner supplied uncontrolled child attributes")
			}
			return valid, nil
		},
	}
	observation := runner.probe(context.Background())
	if observation.Topology != setupcheck.StatusPass || observation.Capabilities != setupcheck.StatusFail || observation.Schema != setupcheck.StatusBlocked {
		t.Fatalf("probe = %#v", observation)
	}

	for _, test := range []linuxSetupDatabaseProbeRunner{
		{
			executable: func() (string, error) { return "/opt/carlina-gallery/current/galleryd", nil },
			identity:   func() (setupProcessIdentity, bool) { return setupProcessIdentity{}, true },
			runChild: func(context.Context, string, setupProcessIdentity) ([]byte, error) {
				t.Fatal("child ran with zero identity")
				return nil, nil
			},
		},
		{
			executable: func() (string, error) { return "/opt/carlina-gallery/current/galleryd", nil },
			identity:   func() (setupProcessIdentity, bool) { return setupProcessIdentity{uid: 1001, gid: 1001}, true },
			runChild: func(context.Context, string, setupProcessIdentity) ([]byte, error) {
				return []byte(`{"version":99}`), nil
			},
		},
		{
			executable: func() (string, error) { return "/opt/carlina-gallery/current/galleryd", nil },
			identity:   func() (setupProcessIdentity, bool) { return setupProcessIdentity{uid: 1001, gid: 1001}, true },
			runChild: func(context.Context, string, setupProcessIdentity) ([]byte, error) {
				return nil, errors.New("private child failure")
			},
		},
	} {
		observation := test.probe(context.Background())
		if observation != blockedSetupDatabaseObservation() {
			t.Fatalf("blocked child outcome = %#v", observation)
		}
	}
}

func TestSetupDatabaseProbeRejectsWrongOSIdentity(t *testing.T) {
	if runningAsSetupDatabaseServiceIdentity() {
		t.Skip("test process is the fixed service identity")
	}
	var stdout bytes.Buffer
	err := runSetupDatabaseProbe(nil, &stdout, &bytes.Buffer{})
	if err == nil || err.Error() != "setup database-probe is unavailable" || stdout.Len() != 0 {
		t.Fatalf("wrong-identity probe = %v, stdout=%q", err, stdout.String())
	}
}

func TestSetupProbeBoundedOutput(t *testing.T) {
	output := newSetupProbeBoundedOutput(3)
	if _, err := output.Write([]byte("four")); err != nil || !output.Truncated() || string(output.Bytes()) != "fou" {
		t.Fatalf("bounded output = %q, truncated=%v, err=%v", output.Bytes(), output.Truncated(), err)
	}
}
