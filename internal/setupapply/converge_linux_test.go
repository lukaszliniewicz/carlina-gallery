//go:build linux

package setupapply

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

func TestConvergeIdentityAndDataCreatesAndRerunsExactly(t *testing.T) {
	plan, config, observer, runner, service := newConvergeFixture(t)
	result, err := convergeIdentityAndDataWithConfig(context.Background(), plan, config)
	if err != nil {
		t.Fatalf("convergeIdentityAndDataWithConfig() error = %v", err)
	}
	wantCreated := HostResult{
		Group: StatusCreated, User: StatusCreated, DataRoot: StatusCreated, ManagedOriginals: StatusCreated,
		Derivatives: StatusCreated, Staging: StatusCreated, Quarantine: StatusCreated, Backups: StatusCreated,
	}
	if result != wantCreated {
		t.Fatalf("initial result = %#v, want %#v", result, wantCreated)
	}
	if !runner.sawDeadline || !sameCommands(runner.commands, []hostCommand{hostCommandGroupAdd, hostCommandUserAdd}) {
		t.Fatalf("commands = %#v deadline=%v", runner.commands, runner.sawDeadline)
	}
	assertDataDirectories(t, plan, config.root, service)

	result, err = convergeIdentityAndDataWithConfig(context.Background(), plan, config)
	if err != nil {
		t.Fatalf("exact rerun error = %v", err)
	}
	wantUnchanged := HostResult{
		Group: StatusUnchanged, User: StatusUnchanged, DataRoot: StatusUnchanged, ManagedOriginals: StatusUnchanged,
		Derivatives: StatusUnchanged, Staging: StatusUnchanged, Quarantine: StatusUnchanged, Backups: StatusUnchanged,
	}
	if result != wantUnchanged {
		t.Fatalf("exact rerun result = %#v, want %#v", result, wantUnchanged)
	}
	if !sameCommands(runner.commands, []hostCommand{hostCommandGroupAdd, hostCommandUserAdd}) || !validExactIdentity(observer.value) {
		t.Fatalf("rerun mutated account: %#v %#v", runner.commands, observer.value)
	}
}

func TestConvergeIdentityAndDataResumesDirectoryStates(t *testing.T) {
	t.Run("partial data root", func(t *testing.T) {
		plan, config, _, runner, service := newConvergeFixture(t)
		setExactIdentity(runner.observer, service)
		if err := makeOwnedDirectory(plan.Authority.Installation.DataRoot, dataRootMode, config.root.uid, service.GID); err != nil {
			t.Fatal(err)
		}
		result, err := convergeIdentityAndDataWithConfig(context.Background(), plan, config)
		if err != nil {
			t.Fatalf("resume error = %v", err)
		}
		if result.Group != StatusUnchanged || result.User != StatusUnchanged || result.DataRoot != StatusUnchanged ||
			result.ManagedOriginals != StatusCreated || result.Derivatives != StatusCreated || result.Staging != StatusCreated ||
			result.Quarantine != StatusCreated || result.Backups != StatusCreated {
			t.Fatalf("partial resume result = %#v", result)
		}
		if len(runner.commands) != 0 {
			t.Fatalf("partial resume invoked account commands: %#v", runner.commands)
		}
		assertDataDirectories(t, plan, config.root, service)
	})

	t.Run("fsync failure then resume", func(t *testing.T) {
		plan, config, _, runner, service := newConvergeFixture(t)
		setExactIdentity(runner.observer, service)
		config.syncDir = func(int) error { return errors.New("injected private failure") }
		_, err := convergeIdentityAndDataWithConfig(context.Background(), plan, config)
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("fsync failure error = %v", err)
		}
		if info, statErr := os.Stat(plan.Authority.Installation.DataRoot); statErr != nil || !info.IsDir() || info.Mode().Perm() != dataRootMode {
			t.Fatalf("data root was not resumable after fsync failure: %v %#v", statErr, info)
		}
		config.syncDir = unix.Fsync
		result, err := convergeIdentityAndDataWithConfig(context.Background(), plan, config)
		if err != nil {
			t.Fatalf("resume after fsync error = %v", err)
		}
		if result.DataRoot != StatusUnchanged || result.ManagedOriginals != StatusCreated || result.Backups != StatusCreated {
			t.Fatalf("fsync resume result = %#v", result)
		}
		assertDataDirectories(t, plan, config.root, service)
	})

	t.Run("exact rerun repairs durability", func(t *testing.T) {
		plan, config, _, runner, _ := newConvergeFixture(t)
		setExactIdentity(runner.observer, userObservation{Exists: true, UID: runner.uid, GID: runner.gid, Home: "/nonexistent", Shell: "/usr/sbin/nologin"})
		if _, err := convergeIdentityAndDataWithConfig(context.Background(), plan, config); err != nil {
			t.Fatalf("initial converge error = %v", err)
		}
		config.syncDir = func(int) error { return errors.New("injected durability failure") }
		if _, err := convergeIdentityAndDataWithConfig(context.Background(), plan, config); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("exact rerun without durability error = %v", err)
		}
		config.syncDir = unix.Fsync
		result, err := convergeIdentityAndDataWithConfig(context.Background(), plan, config)
		if err != nil || result.DataRoot != StatusUnchanged || result.Backups != StatusUnchanged {
			t.Fatalf("repaired exact rerun result=%#v error=%v", result, err)
		}
	})
}

func TestConvergeIdentityAndDataRejectsExistingAccountMismatchBeforeCommands(t *testing.T) {
	for _, test := range []struct {
		name  string
		value identityObservation
	}{
		{name: "invalid existing group", value: identityObservation{Group: groupObservation{Exists: true, GID: 0}}},
		{name: "user exists without group", value: identityObservation{User: userObservation{Exists: true, UID: 100, GID: 100, Home: "/nonexistent", Shell: "/usr/sbin/nologin"}}},
		{name: "wrong primary group", value: identityObservation{Group: groupObservation{Exists: true, GID: 100}, User: userObservation{Exists: true, UID: 101, GID: 102, Home: "/nonexistent", Shell: "/usr/sbin/nologin"}}},
		{name: "ordinary shell", value: identityObservation{Group: groupObservation{Exists: true, GID: 100}, User: userObservation{Exists: true, UID: 101, GID: 100, Home: "/nonexistent", Shell: "/bin/bash"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan, config, observer, runner, _ := newConvergeFixture(t)
			observer.value = test.value
			_, err := convergeIdentityAndDataWithConfig(context.Background(), plan, config)
			if !errors.Is(err, ErrConflict) {
				t.Fatalf("mismatch error = %v", err)
			}
			if len(runner.commands) != 0 {
				t.Fatalf("mismatch invoked account commands: %#v", runner.commands)
			}
			if _, statErr := os.Lstat(plan.Authority.Installation.DataRoot); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("mismatch mutated data root: %v", statErr)
			}
		})
	}
}

func TestFixedIdentityCommandsAreClosedBoundedAndRedacted(t *testing.T) {
	name, args, ok := fixedHostCommand(hostCommandGroupAdd)
	if !ok || name != groupaddCommand || strings.Join(args, "\x00") != "--system\x00nc-gallery" {
		t.Fatalf("groupadd command = %q %#v %v", name, args, ok)
	}
	name, args, ok = fixedHostCommand(hostCommandUserAdd)
	if !ok || name != useraddCommand || strings.Join(args, "\x00") != "--system\x00--gid\x00nc-gallery\x00--home-dir\x00/nonexistent\x00--no-create-home\x00--shell\x00/usr/sbin/nologin\x00nc-gallery" {
		t.Fatalf("useradd command = %q %#v %v", name, args, ok)
	}
	if _, _, ok := fixedHostCommand(hostCommand(99)); ok {
		t.Fatal("unknown host command was accepted")
	}

	plan, config, _, runner, _ := newConvergeFixture(t)
	runner.err = errors.New("private command output /very/private/path")
	_, err := convergeIdentityAndDataWithConfig(context.Background(), plan, config)
	if !errors.Is(err, ErrUnavailable) || strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "path") {
		t.Fatalf("command failure leaked or was not redacted: %v", err)
	}
	if !runner.sawDeadline || !sameCommands(runner.commands, []hostCommand{hostCommandGroupAdd}) {
		t.Fatalf("command failure did not use bounded fixed runner: %#v deadline=%v", runner.commands, runner.sawDeadline)
	}
}

func TestConvergeIdentityAcceptsExactConcurrentCreatorAfterCommandFailure(t *testing.T) {
	plan, config, observer, runner, service := newConvergeFixture(t)
	runner.err = errors.New("simulated already exists")
	runner.mutateBeforeError = true

	result, err := convergeIdentityAndDataWithConfig(context.Background(), plan, config)
	if err != nil {
		t.Fatalf("concurrent exact creator error = %v", err)
	}
	if result.Group != StatusUnchanged || result.User != StatusUnchanged ||
		!sameCommands(runner.commands, []hostCommand{hostCommandGroupAdd, hostCommandUserAdd}) ||
		!validExactIdentity(observer.value) {
		t.Fatalf("concurrent exact creator result=%#v commands=%#v identity=%#v", result, runner.commands, observer.value)
	}
	assertDataDirectories(t, plan, config.root, service)
}

func TestConvergeIdentityAndDataRejectsUnsafeDataPaths(t *testing.T) {
	for _, test := range []struct {
		name  string
		setup func(t *testing.T, plan InitialPlan, config convergeConfig, service userObservation)
		want  error
	}{
		{
			name: "data root symlink",
			setup: func(t *testing.T, plan InitialPlan, _ convergeConfig, _ userObservation) {
				t.Helper()
				if err := os.Symlink("outside", plan.Authority.Installation.DataRoot); err != nil {
					t.Fatal(err)
				}
			},
			want: ErrUnsafe,
		},
		{
			name: "data root fifo",
			setup: func(t *testing.T, plan InitialPlan, _ convergeConfig, _ userObservation) {
				t.Helper()
				if err := unix.Mkfifo(plan.Authority.Installation.DataRoot, dataRootMode); err != nil {
					t.Fatal(err)
				}
			},
			want: ErrUnsafe,
		},
		{
			name: "data root wrong mode",
			setup: func(t *testing.T, plan InitialPlan, config convergeConfig, service userObservation) {
				t.Helper()
				if err := makeOwnedDirectory(plan.Authority.Installation.DataRoot, 0o700, config.root.uid, service.GID); err != nil {
					t.Fatal(err)
				}
			},
			want: ErrConflict,
		},
		{
			name: "child symlink",
			setup: func(t *testing.T, plan InitialPlan, config convergeConfig, service userObservation) {
				t.Helper()
				if err := makeOwnedDirectory(plan.Authority.Installation.DataRoot, dataRootMode, config.root.uid, service.GID); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("outside", plan.Authority.Installation.ManagedOriginalsRoot); err != nil {
					t.Fatal(err)
				}
			},
			want: ErrUnsafe,
		},
		{
			name: "data root wrong group contract",
			setup: func(t *testing.T, plan InitialPlan, config convergeConfig, _ userObservation) {
				t.Helper()
				if err := makeOwnedDirectory(plan.Authority.Installation.DataRoot, dataRootMode, config.root.uid, config.root.gid); err != nil {
					t.Fatal(err)
				}
			},
			want: ErrConflict,
		},
		{
			name: "child wrong mode",
			setup: func(t *testing.T, plan InitialPlan, config convergeConfig, service userObservation) {
				t.Helper()
				if err := makeOwnedDirectory(plan.Authority.Installation.DataRoot, dataRootMode, config.root.uid, service.GID); err != nil {
					t.Fatal(err)
				}
				if err := makeOwnedDirectory(plan.Authority.Installation.ManagedOriginalsRoot, 0o700, service.UID, service.GID); err != nil {
					t.Fatal(err)
				}
			},
			want: ErrConflict,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan, config, _, runner, service := newConvergeFixture(t)
			setExactIdentity(runner.observer, service)
			if test.name == "data root wrong group contract" {
				service.GID++
				setExactIdentity(runner.observer, service)
			}
			test.setup(t, plan, config, service)
			_, err := convergeIdentityAndDataWithConfig(context.Background(), plan, config)
			if !errors.Is(err, test.want) {
				t.Fatalf("unsafe path error = %v, want %v", err, test.want)
			}
			if len(runner.commands) != 0 {
				t.Fatalf("exact pre-existing identity invoked commands: %#v", runner.commands)
			}
		})
	}
}

func TestConvergeIdentityAndDataRejectsUnsafeOrMissingAncestors(t *testing.T) {
	for _, test := range []struct {
		name  string
		setup func(t *testing.T, anchor string) string
	}{
		{
			name:  "missing custom ancestor",
			setup: func(_ *testing.T, anchor string) string { return filepath.Join(anchor, "missing", "data") },
		},
		{
			name: "symlink ancestor",
			setup: func(t *testing.T, anchor string) string {
				t.Helper()
				unsafe := filepath.Join(anchor, "unsafe")
				if err := os.Symlink("outside", unsafe); err != nil {
					t.Fatal(err)
				}
				return filepath.Join(unsafe, "data")
			},
		},
		{
			name: "shared writable anchor",
			setup: func(t *testing.T, anchor string) string {
				t.Helper()
				if err := os.Chmod(anchor, 0o777); err != nil {
					t.Fatal(err)
				}
				return filepath.Join(anchor, "data")
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan, config, _, runner, service := newConvergeFixture(t)
			setExactIdentity(runner.observer, service)
			dataRoot := test.setup(t, config.anchor)
			plan = withDataRoot(t, plan, dataRoot)
			_, err := convergeIdentityAndDataWithConfig(context.Background(), plan, config)
			if !errors.Is(err, ErrUnsafe) {
				t.Fatalf("ancestor error = %v", err)
			}
			if len(runner.commands) != 0 {
				t.Fatalf("exact identity invoked commands: %#v", runner.commands)
			}
		})
	}
}

func TestConvergeIdentityAndDataRejectsCanceledAndInvalidPlansWithoutMutation(t *testing.T) {
	t.Run("canceled", func(t *testing.T) {
		plan, config, _, runner, _ := newConvergeFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := convergeIdentityAndDataWithConfig(ctx, plan, config)
		if !errors.Is(err, ErrUnavailable) || len(runner.commands) != 0 {
			t.Fatalf("canceled result error=%v commands=%#v", err, runner.commands)
		}
		if _, statErr := os.Lstat(plan.Authority.Installation.DataRoot); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("canceled request mutated data root: %v", statErr)
		}
	})
	t.Run("invalid sealed plan", func(t *testing.T) {
		plan, config, _, runner, _ := newConvergeFixture(t)
		plan.Authority.Installation.Digest = "invalid"
		_, err := convergeIdentityAndDataWithConfig(context.Background(), plan, config)
		if !errors.Is(err, ErrInvalidInput) || len(runner.commands) != 0 {
			t.Fatalf("invalid plan result error=%v commands=%#v", err, runner.commands)
		}
		if _, statErr := os.Lstat(plan.Authority.Installation.DataRoot); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("invalid plan mutated data root: %v", statErr)
		}
	})
	t.Run("production root requirement", func(t *testing.T) {
		plan, config, _, runner, _ := newConvergeFixture(t)
		config.requireRoot = true
		config.isRoot = func() bool { return false }
		_, err := convergeIdentityAndDataWithConfig(context.Background(), plan, config)
		if !errors.Is(err, ErrUnavailable) || len(runner.commands) != 0 {
			t.Fatalf("root requirement error=%v commands=%#v", err, runner.commands)
		}
	})
}

type fakeIdentityObserver struct {
	value identityObservation
	err   error
}

func (observer *fakeIdentityObserver) observe() (identityObservation, error) {
	if observer.err != nil {
		return identityObservation{}, observer.err
	}
	return observer.value, nil
}

type fakeHostRunner struct {
	observer          *fakeIdentityObserver
	uid, gid          int
	commands          []hostCommand
	err               error
	mutateBeforeError bool
	sawDeadline       bool
}

func (runner *fakeHostRunner) run(ctx context.Context, command hostCommand) error {
	if _, ok := ctx.Deadline(); ok {
		runner.sawDeadline = true
	}
	runner.commands = append(runner.commands, command)
	if runner.err != nil && !runner.mutateBeforeError {
		return runner.err
	}
	switch command {
	case hostCommandGroupAdd:
		runner.observer.value.Group = groupObservation{Exists: true, GID: runner.gid}
	case hostCommandUserAdd:
		runner.observer.value.User = userObservation{Exists: true, UID: runner.uid, GID: runner.gid, Home: "/nonexistent", Shell: "/usr/sbin/nologin"}
	default:
		return errors.New("unexpected fake command")
	}
	return runner.err
}

func newConvergeFixture(t *testing.T) (InitialPlan, convergeConfig, *fakeIdentityObserver, *fakeHostRunner, userObservation) {
	t.Helper()
	anchor := t.TempDir()
	input, _ := testInputAndConfigAt(t, anchor)
	uid, gid := convergerTestIDs()
	observer := &fakeIdentityObserver{}
	runner := &fakeHostRunner{observer: observer, uid: uid, gid: gid}
	config := convergeConfig{
		isRoot:   func() bool { return true },
		anchor:   anchor,
		root:     owner{uid: os.Geteuid(), gid: os.Getegid()},
		identity: observer,
		runner:   runner,
		syncDir:  unix.Fsync,
	}
	return InitialPlan{Authority: input}, config, observer, runner, userObservation{Exists: true, UID: uid, GID: gid, Home: "/nonexistent", Shell: "/usr/sbin/nologin"}
}

func convergerTestIDs() (int, int) {
	uid, gid := os.Geteuid(), os.Getegid()
	if uid == 0 {
		uid = 1
	}
	if gid == 0 {
		gid = 1
	}
	return uid, gid
}

func setExactIdentity(observer *fakeIdentityObserver, service userObservation) {
	observer.value = identityObservation{Group: groupObservation{Exists: true, GID: service.GID}, User: service}
}

func withDataRoot(t *testing.T, plan InitialPlan, dataRoot string) InitialPlan {
	t.Helper()
	document := plan.Authority.Installation
	document.DataRoot = dataRoot
	document.ManagedOriginalsRoot = filepath.Join(dataRoot, "managed-originals")
	document.DerivativesRoot = filepath.Join(dataRoot, "derivatives")
	document.StagingRoot = filepath.Join(dataRoot, "staging")
	document.QuarantineRoot = filepath.Join(dataRoot, "quarantine")
	document.BackupRoot = filepath.Join(dataRoot, "backups")
	sealed, err := setup.SealInstallationDocument(document)
	if err != nil {
		t.Fatalf("SealInstallationDocument() error = %v", err)
	}
	plan.Authority.Installation = sealed
	return plan
}

func makeOwnedDirectory(path string, mode os.FileMode, uid, gid int) error {
	if err := os.Mkdir(path, mode); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("directory metadata unavailable")
	}
	if int(stat.Uid) != uid || int(stat.Gid) != gid {
		if err := os.Chown(path, uid, gid); err != nil {
			return err
		}
	}
	return os.Chmod(path, mode)
}

func assertDataDirectories(t *testing.T, plan InitialPlan, root owner, service userObservation) {
	t.Helper()
	for _, contract := range dataDirectoryContracts(plan.Authority.Installation, service, root) {
		info, err := os.Lstat(contract.path)
		if err != nil || !info.IsDir() || info.Mode().Perm() != os.FileMode(contract.mode) {
			t.Fatalf("directory contract %q stat=%v info=%#v", contract.path, err, info)
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || int(stat.Uid) != contract.uid || int(stat.Gid) != contract.gid {
			t.Fatalf("directory contract %q ownership=%#v", contract.path, info.Sys())
		}
	}
}

func sameCommands(got, want []hostCommand) bool {
	if len(got) != len(want) {
		return false
	}
	for index := range got {
		if got[index] != want[index] {
			return false
		}
	}
	return true
}
