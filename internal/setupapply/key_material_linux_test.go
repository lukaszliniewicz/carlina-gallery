//go:build linux

package setupapply

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

func TestConvergeKeyMaterialCreatesLoadsAndReruns(t *testing.T) {
	plan, config, service := newKeyMaterialFixture(t, bytes.NewReader(bytes.Repeat([]byte{0x41}, keyMaterialBytes)))
	result, err := convergeKeyMaterialWithConfig(context.Background(), plan, config)
	if err != nil {
		t.Fatalf("convergeKeyMaterialWithConfig() error = %v", err)
	}
	if result != (KeyMaterialResult{ActiveKey: StatusCreated, PreviousManifest: StatusCreated}) {
		t.Fatalf("initial result = %#v", result)
	}
	assertKeyMaterialFiles(t, plan, service)
	contents, err := os.ReadFile(plan.Authority.Installation.ActiveKeyFile)
	if err != nil || !bytes.Equal(contents, bytes.Repeat([]byte{0x41}, keyMaterialBytes)) {
		t.Fatal("generated active key did not match deterministic reader")
	}
	if keyring, loadErr := identity.LoadCredentialKeyring(plan.Authority.Installation.ActiveKeyFile, plan.Authority.Installation.ActiveKeyID, plan.Authority.Installation.PreviousKeyManifestFile); loadErr != nil || keyring.ActiveKeyID() != plan.Authority.Installation.ActiveKeyID || len(keyring.PreviousKeyIDs()) != 0 {
		t.Fatalf("active-only keyring did not load: %v", loadErr)
	}

	result, err = convergeKeyMaterialWithConfig(context.Background(), plan, config)
	if err != nil {
		t.Fatalf("exact rerun error = %v", err)
	}
	if result != (KeyMaterialResult{ActiveKey: StatusUnchanged, PreviousManifest: StatusUnchanged}) {
		t.Fatalf("exact rerun result = %#v", result)
	}
}

func TestConvergeKeyMaterialAcceptsAllZeroGeneratedKey(t *testing.T) {
	plan, config, service := newKeyMaterialFixture(t, bytes.NewReader(make([]byte, keyMaterialBytes)))
	result, err := convergeKeyMaterialWithConfig(context.Background(), plan, config)
	if err != nil || result != (KeyMaterialResult{ActiveKey: StatusCreated, PreviousManifest: StatusCreated}) {
		t.Fatalf("all-zero generated key result=%#v err=%v", result, err)
	}
	assertKeyMaterialFiles(t, plan, service)
}

func TestConvergeKeyMaterialPreflightConflictPreventsMissingWrites(t *testing.T) {
	for _, test := range []struct {
		name  string
		setup func(t *testing.T, plan InitialPlan, service userObservation)
		check func(t *testing.T, plan InitialPlan)
	}{
		{
			name: "active key conflict before manifest",
			setup: func(t *testing.T, plan InitialPlan, service userObservation) {
				t.Helper()
				if err := writeExistingKeyMaterial(plan.Authority.Installation.ActiveKeyFile, bytes.Repeat([]byte{0x41}, keyMaterialBytes), service); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(plan.Authority.Installation.ActiveKeyFile, 0o644); err != nil {
					t.Fatal(err)
				}
			},
			check: func(t *testing.T, plan InitialPlan) {
				t.Helper()
				if _, err := os.Lstat(plan.Authority.Installation.PreviousKeyManifestFile); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("manifest appeared after active conflict: %v", err)
				}
			},
		},
		{
			name: "manifest conflict before active key",
			setup: func(t *testing.T, plan InitialPlan, service userObservation) {
				t.Helper()
				if err := writeExistingKeyMaterial(plan.Authority.Installation.PreviousKeyManifestFile, []byte(`{"version":1,"keys":[{}]}`), service); err != nil {
					t.Fatal(err)
				}
			},
			check: func(t *testing.T, plan InitialPlan) {
				t.Helper()
				if _, err := os.Lstat(plan.Authority.Installation.ActiveKeyFile); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("active key appeared after manifest conflict: %v", err)
				}
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan, config, service := newKeyMaterialFixture(t, bytes.NewReader(bytes.Repeat([]byte{0x41}, keyMaterialBytes)))
			test.setup(t, plan, service)
			_, err := convergeKeyMaterialWithConfig(context.Background(), plan, config)
			if !errors.Is(err, ErrConflict) {
				t.Fatalf("preflight conflict error = %v", err)
			}
			test.check(t, plan)
		})
	}
}

func TestConvergeKeyMaterialRejectsUnsafeOrWrongExistingTargets(t *testing.T) {
	for _, test := range []struct {
		name  string
		setup func(t *testing.T, plan InitialPlan, service userObservation)
		want  error
	}{
		{
			name: "active key symlink",
			setup: func(t *testing.T, plan InitialPlan, _ userObservation) {
				t.Helper()
				if err := os.Symlink("other", plan.Authority.Installation.ActiveKeyFile); err != nil {
					t.Fatal(err)
				}
			},
			want: ErrUnsafe,
		},
		{
			name: "manifest fifo",
			setup: func(t *testing.T, plan InitialPlan, _ userObservation) {
				t.Helper()
				if err := unix.Mkfifo(plan.Authority.Installation.PreviousKeyManifestFile, keyMaterialFileMode); err != nil {
					t.Fatal(err)
				}
			},
			want: ErrUnsafe,
		},
		{
			name: "active key wrong size",
			setup: func(t *testing.T, plan InitialPlan, service userObservation) {
				t.Helper()
				if err := writeExistingKeyMaterial(plan.Authority.Installation.ActiveKeyFile, bytes.Repeat([]byte{0x41}, keyMaterialBytes-1), service); err != nil {
					t.Fatal(err)
				}
			},
			want: ErrConflict,
		},
		{
			name: "manifest wrong canonical content",
			setup: func(t *testing.T, plan InitialPlan, service userObservation) {
				t.Helper()
				if err := writeExistingKeyMaterial(plan.Authority.Installation.PreviousKeyManifestFile, []byte(`{"keys":[],"version":1}`), service); err != nil {
					t.Fatal(err)
				}
			},
			want: ErrConflict,
		},
		{
			name: "service ownership mismatch",
			setup: func(t *testing.T, plan InitialPlan, _ userObservation) {
				t.Helper()
				if err := os.WriteFile(plan.Authority.Installation.ActiveKeyFile, bytes.Repeat([]byte{0x41}, keyMaterialBytes), keyMaterialFileMode); err != nil {
					t.Fatal(err)
				}
			},
			want: ErrConflict,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan, config, service := newKeyMaterialFixture(t, bytes.NewReader(bytes.Repeat([]byte{0x41}, keyMaterialBytes)))
			if test.name == "service ownership mismatch" {
				service.GID++
				setExactIdentity(config.identity.(*fakeIdentityObserver), service)
			}
			test.setup(t, plan, service)
			_, err := convergeKeyMaterialWithConfig(context.Background(), plan, config)
			if !errors.Is(err, test.want) {
				t.Fatalf("existing target error = %v, want %v", err, test.want)
			}
		})
	}
}

func TestConvergeKeyMaterialRejectsUnsafeOrWrongConfigurationParent(t *testing.T) {
	for _, test := range []struct {
		name  string
		setup func(t *testing.T, plan InitialPlan, config keyMaterialConfig)
		want  error
	}{
		{
			name: "parent wrong mode",
			setup: func(t *testing.T, _ InitialPlan, config keyMaterialConfig) {
				t.Helper()
				if err := os.Chmod(config.parentPath, 0o700); err != nil {
					t.Fatal(err)
				}
			},
			want: ErrConflict,
		},
		{
			name: "parent symlink",
			setup: func(t *testing.T, _ InitialPlan, config keyMaterialConfig) {
				t.Helper()
				if err := os.Remove(config.parentPath); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("outside", config.parentPath); err != nil {
					t.Fatal(err)
				}
			},
			want: ErrUnsafe,
		},
		{
			name: "missing parent",
			setup: func(t *testing.T, _ InitialPlan, config keyMaterialConfig) {
				t.Helper()
				if err := os.Remove(config.parentPath); err != nil {
					t.Fatal(err)
				}
			},
			want: ErrUnsafe,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan, config, _ := newKeyMaterialFixture(t, bytes.NewReader(bytes.Repeat([]byte{0x41}, keyMaterialBytes)))
			test.setup(t, plan, config)
			_, err := convergeKeyMaterialWithConfig(context.Background(), plan, config)
			if !errors.Is(err, test.want) {
				t.Fatalf("configuration parent error = %v, want %v", err, test.want)
			}
			assertNoKeyMaterialFinals(t, plan)
		})
	}
}

func TestConvergeKeyMaterialRejectsExistingKeyringLoadBeforeMissingManifestWrite(t *testing.T) {
	plan, config, service := newKeyMaterialFixture(t, bytes.NewReader(bytes.Repeat([]byte{0x41}, keyMaterialBytes)))
	if err := writeExistingKeyMaterial(plan.Authority.Installation.ActiveKeyFile, bytes.Repeat([]byte{0x41}, keyMaterialBytes), service); err != nil {
		t.Fatal(err)
	}
	config.loadActiveOnlyKeyring = func(string, string, string) error { return errors.New("private keyring failure") }
	_, err := convergeKeyMaterialWithConfig(context.Background(), plan, config)
	if !errors.Is(err, ErrConflict) || strings.Contains(err.Error(), "private") {
		t.Fatalf("keyring preflight error leaked or was not conflict: %v", err)
	}
	if _, statErr := os.Lstat(plan.Authority.Installation.PreviousKeyManifestFile); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("missing manifest was created after failed keyring validation: %v", statErr)
	}
}

func TestConvergeKeyMaterialFailureAndResumeBehavior(t *testing.T) {
	t.Run("random failure", func(t *testing.T) {
		plan, config, _ := newKeyMaterialFixture(t, failingReader{})
		_, err := convergeKeyMaterialWithConfig(context.Background(), plan, config)
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("random failure = %v", err)
		}
		assertNoKeyMaterialFinals(t, plan)
	})
	for _, test := range []struct {
		name   string
		adjust func(*keyMaterialConfig)
	}{
		{
			name: "write failure cleans temporary",
			adjust: func(config *keyMaterialConfig) {
				config.write = func(*os.File, []byte) error { return errors.New("private write failure") }
			},
		},
		{
			name: "file sync failure cleans temporary",
			adjust: func(config *keyMaterialConfig) {
				config.syncFile = func(int) error { return errors.New("private sync failure") }
			},
		},
		{
			name: "rename failure cleans temporary",
			adjust: func(config *keyMaterialConfig) {
				config.renameNoReplace = func(int, string, int, string) error { return unix.EIO }
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan, config, _ := newKeyMaterialFixture(t, bytes.NewReader(bytes.Repeat([]byte{0x41}, keyMaterialBytes)))
			test.adjust(&config)
			_, err := convergeKeyMaterialWithConfig(context.Background(), plan, config)
			if !errors.Is(err, ErrUnavailable) {
				t.Fatalf("%s error = %v", test.name, err)
			}
			assertNoKeyMaterialFinals(t, plan)
			entries, readErr := os.ReadDir(filepath.Dir(plan.Authority.Installation.ActiveKeyFile))
			if readErr != nil || len(entries) != 0 {
				t.Fatalf("temporary material remained: %v %#v", readErr, entries)
			}
		})
	}

	t.Run("cancellation after temporary write cleans temporary", func(t *testing.T) {
		plan, config, _ := newKeyMaterialFixture(t, bytes.NewReader(bytes.Repeat([]byte{0x41}, keyMaterialBytes)))
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		config.write = func(file *os.File, contents []byte) error {
			if err := writeAll(file, contents); err != nil {
				return err
			}
			cancel()
			return nil
		}
		_, err := convergeKeyMaterialWithConfig(ctx, plan, config)
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("canceled write error = %v", err)
		}
		assertNoKeyMaterialFinals(t, plan)
	})

	t.Run("parent sync failure is resumed and exact files are resynced", func(t *testing.T) {
		plan, config, service := newKeyMaterialFixture(t, bytes.NewReader(bytes.Repeat([]byte{0x41}, keyMaterialBytes)))
		config.syncDir = func(int) error { return errors.New("private parent sync failure") }
		_, err := convergeKeyMaterialWithConfig(context.Background(), plan, config)
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("parent sync failure = %v", err)
		}
		if _, statErr := os.Lstat(plan.Authority.Installation.ActiveKeyFile); statErr != nil {
			t.Fatalf("published key missing after parent fsync failure: %v", statErr)
		}
		config.syncDir = unix.Fsync
		result, err := convergeKeyMaterialWithConfig(context.Background(), plan, config)
		if err != nil || result.ActiveKey != StatusUnchanged || result.PreviousManifest != StatusCreated {
			t.Fatalf("parent-sync resume result=%#v err=%v", result, err)
		}
		assertKeyMaterialFiles(t, plan, service)
	})
}

func TestConvergeKeyMaterialResyncsExactExistingFiles(t *testing.T) {
	plan, config, service := newKeyMaterialFixture(t, bytes.NewReader(bytes.Repeat([]byte{0x41}, keyMaterialBytes)))
	if _, err := convergeKeyMaterialWithConfig(context.Background(), plan, config); err != nil {
		t.Fatal(err)
	}
	fileSyncs, directorySyncs := 0, 0
	config.syncFile = func(fd int) error { fileSyncs++; return unix.Fsync(fd) }
	config.syncDir = func(fd int) error { directorySyncs++; return unix.Fsync(fd) }
	result, err := convergeKeyMaterialWithConfig(context.Background(), plan, config)
	if err != nil || result != (KeyMaterialResult{ActiveKey: StatusUnchanged, PreviousManifest: StatusUnchanged}) {
		t.Fatalf("resync result=%#v err=%v", result, err)
	}
	if fileSyncs != 2 || directorySyncs != 2 {
		t.Fatalf("exact existing files were not both resynced: files=%d directories=%d", fileSyncs, directorySyncs)
	}
	assertKeyMaterialFiles(t, plan, service)
}

func TestConvergeKeyMaterialAcceptsNoReplaceRaceWinner(t *testing.T) {
	plan, config, service := newKeyMaterialFixture(t, bytes.NewReader(bytes.Repeat([]byte{0x41}, keyMaterialBytes)))
	activePath := plan.Authority.Installation.ActiveKeyFile
	config.renameNoReplace = func(oldDirectory int, oldName string, newDirectory int, newName string) error {
		if newName != filepath.Base(activePath) {
			return renameNoReplace(oldDirectory, oldName, newDirectory, newName)
		}
		if err := writeExistingKeyMaterial(activePath, bytes.Repeat([]byte{0x42}, keyMaterialBytes), service); err != nil {
			return err
		}
		return unix.EEXIST
	}
	result, err := convergeKeyMaterialWithConfig(context.Background(), plan, config)
	if err != nil {
		t.Fatalf("race winner error = %v", err)
	}
	if result.ActiveKey != StatusUnchanged || result.PreviousManifest != StatusCreated {
		t.Fatalf("race winner result = %#v", result)
	}
	assertKeyMaterialFiles(t, plan, service)
	if keyring, loadErr := identity.LoadCredentialKeyring(activePath, plan.Authority.Installation.ActiveKeyID, plan.Authority.Installation.PreviousKeyManifestFile); loadErr != nil || !keyring.ContainsKey(plan.Authority.Installation.ActiveKeyID) {
		t.Fatalf("race winner keyring did not load: %v", loadErr)
	}
}

func TestConvergeKeyMaterialRejectsAccountRootPlanAndContextBeforeMutation(t *testing.T) {
	tests := []struct {
		name   string
		adjust func(*InitialPlan, *keyMaterialConfig)
		ctx    context.Context
		want   error
	}{
		{
			name: "account mismatch",
			adjust: func(_ *InitialPlan, config *keyMaterialConfig) {
				config.identity.(*fakeIdentityObserver).value = identityObservation{}
			},
			ctx:  context.Background(),
			want: ErrConflict,
		},
		{
			name: "root required",
			adjust: func(_ *InitialPlan, config *keyMaterialConfig) {
				config.requireRoot = true
				config.isRoot = func() bool { return false }
			},
			ctx:  context.Background(),
			want: ErrUnavailable,
		},
		{
			name:   "invalid plan",
			adjust: func(plan *InitialPlan, _ *keyMaterialConfig) { plan.Authority.Installation.Digest = "invalid" },
			ctx:    context.Background(),
			want:   ErrInvalidInput,
		},
		{
			name:   "canceled context",
			adjust: func(_ *InitialPlan, _ *keyMaterialConfig) {},
			ctx: func() context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			}(),
			want: ErrUnavailable,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			plan, config, _ := newKeyMaterialFixture(t, bytes.NewReader(bytes.Repeat([]byte{0x41}, keyMaterialBytes)))
			test.adjust(&plan, &config)
			_, err := convergeKeyMaterialWithConfig(test.ctx, plan, config)
			if !errors.Is(err, test.want) {
				t.Fatalf("%s error = %v, want %v", test.name, err, test.want)
			}
			if strings.Contains(err.Error(), filepath.Base(plan.Authority.Installation.ActiveKeyFile)) || strings.Contains(err.Error(), "private") {
				t.Fatalf("error leaked protected detail: %v", err)
			}
			assertNoKeyMaterialFinals(t, plan)
		})
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("private random source") }

func newKeyMaterialFixture(t *testing.T, random io.Reader) (InitialPlan, keyMaterialConfig, userObservation) {
	t.Helper()
	anchor := t.TempDir()
	input, _ := testInputAndConfigAt(t, anchor)
	parent := filepath.Join(anchor, "etc", "carlina-gallery")
	if err := os.MkdirAll(parent, configurationDirectoryMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, configurationDirectoryMode); err != nil {
		t.Fatal(err)
	}
	document := input.Installation
	document.ActiveKeyFile = filepath.Join(parent, "credential.key")
	document.PreviousKeyManifestFile = filepath.Join(parent, "credential-previous-keys.json")
	sealed, err := setup.SealInstallationDocument(document)
	if err != nil {
		t.Fatal(err)
	}
	input.Installation = sealed
	uid, gid := convergerTestIDs()
	service := userObservation{Exists: true, UID: uid, GID: gid, Home: "/nonexistent", Shell: "/usr/sbin/nologin"}
	observer := &fakeIdentityObserver{}
	setExactIdentity(observer, service)
	temporary := 0
	config := keyMaterialConfig{
		isRoot:          func() bool { return true },
		anchor:          anchor,
		parentPath:      parent,
		root:            owner{uid: os.Geteuid(), gid: os.Getegid()},
		identity:        observer,
		random:          random,
		write:           writeAll,
		syncFile:        unix.Fsync,
		syncDir:         unix.Fsync,
		renameNoReplace: renameNoReplace,
		temporaryName: func() (string, error) {
			temporary++
			return ".test-key-material-" + string(rune('a'+temporary)), nil
		},
		loadActiveOnlyKeyring: loadActiveOnlyCredentialKeyring,
	}
	return InitialPlan{Authority: input}, config, service
}

func assertKeyMaterialFiles(t *testing.T, plan InitialPlan, service userObservation) {
	t.Helper()
	for _, target := range []struct {
		path string
		size int64
	}{
		{path: plan.Authority.Installation.ActiveKeyFile, size: keyMaterialBytes},
		{path: plan.Authority.Installation.PreviousKeyManifestFile, size: int64(len(emptyPreviousKeyManifest))},
	} {
		info, err := os.Lstat(target.path)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != keyMaterialFileMode || info.Size() != target.size {
			t.Fatalf("key material contract failed: %v %#v", err, info)
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || int(stat.Uid) != service.UID || int(stat.Gid) != service.GID {
			t.Fatalf("key material ownership failed: %#v", info.Sys())
		}
	}
	manifest, err := os.ReadFile(plan.Authority.Installation.PreviousKeyManifestFile)
	if err != nil || !bytes.Equal(manifest, []byte(emptyPreviousKeyManifest)) {
		t.Fatalf("previous manifest is not exact canonical initial bytes: %v", err)
	}
}

func assertNoKeyMaterialFinals(t *testing.T, plan InitialPlan) {
	t.Helper()
	for _, path := range []string{plan.Authority.Installation.ActiveKeyFile, plan.Authority.Installation.PreviousKeyManifestFile} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected key material final file: %v", err)
		}
	}
}

func writeExistingKeyMaterial(path string, contents []byte, service userObservation) error {
	if err := os.WriteFile(path, contents, keyMaterialFileMode); err != nil {
		return err
	}
	if err := os.Chmod(path, keyMaterialFileMode); err != nil {
		return err
	}
	return os.Chown(path, service.UID, service.GID)
}
