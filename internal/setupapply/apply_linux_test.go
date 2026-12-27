//go:build linux

package setupapply

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

func TestApplyInitialAndIdempotent(t *testing.T) {
	input, config := testInputAndConfig(t)
	result, err := applyWithConfig(context.Background(), input, config)
	if err != nil {
		t.Fatalf("applyWithConfig() error = %v", err)
	}
	if result != (Result{Installation: StatusCreated, ReleaseState: StatusCreated, LocalRoots: StatusCreated}) {
		t.Fatalf("initial result = %#v", result)
	}
	targets, err := canonicalTargets(input, config.installationPath)
	if err != nil {
		t.Fatalf("canonicalTargets() error = %v", err)
	}
	stats := make(map[Stage]os.FileInfo, len(targets))
	parents := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		contents, readErr := os.ReadFile(target.path)
		if readErr != nil || string(contents) != string(target.bytes) {
			t.Fatalf("authority %s content read=%v equal=%v", target.stage, readErr, string(contents) == string(target.bytes))
		}
		info, statErr := os.Stat(target.path)
		if statErr != nil {
			t.Fatalf("authority %s metadata stat=%v", target.stage, statErr)
		}
		if info.Mode().Perm() != authorityFileMode {
			t.Fatalf("authority %s metadata mode=%#o", target.stage, info.Mode().Perm())
		}
		stats[target.stage] = info
		parents[filepath.Dir(target.path)] = struct{}{}
	}
	for parent := range parents {
		info, statErr := os.Stat(parent)
		if statErr != nil {
			t.Fatalf("authority parent metadata stat=%v", statErr)
		}
		if !info.IsDir() || info.Mode().Perm() != expectedAuthorityParentMode(t, parent, targets, config) {
			t.Fatalf("authority parent metadata mode=%#o", info.Mode().Perm())
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || int(stat.Uid) != os.Geteuid() || int(stat.Gid) != os.Getegid() {
			t.Fatalf("authority parent ownership not exact")
		}
	}

	result, err = applyWithConfig(context.Background(), input, config)
	if err != nil {
		t.Fatalf("idempotent applyWithConfig() error = %v", err)
	}
	if result != (Result{Installation: StatusUnchanged, ReleaseState: StatusUnchanged, LocalRoots: StatusUnchanged}) {
		t.Fatalf("idempotent result = %#v", result)
	}
	for _, target := range targets {
		after, statErr := os.Stat(target.path)
		if statErr != nil || !os.SameFile(stats[target.stage], after) || !stats[target.stage].ModTime().Equal(after.ModTime()) {
			t.Fatalf("authority %s changed on exact rerun stat=%v", target.stage, statErr)
		}
	}
}

func TestApplyRejectsConflictBeforeLaterWrites(t *testing.T) {
	input, config := testInputAndConfig(t)
	if err := writeFixture(config, input.Installation.ReleaseStateFile, []byte("wrong"), authorityFileMode); err != nil {
		t.Fatal(err)
	}
	_, err := applyWithConfig(context.Background(), input, config)
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("applyWithConfig() error = %v, want conflict", err)
	}
	if _, statErr := os.Lstat(config.installationPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("installation created before later conflict: %v", statErr)
	}
	if _, statErr := os.Lstat(input.Installation.LocalRootManifestFile); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("local-root authority created before conflict: %v", statErr)
	}
}

func TestApplyRetainsStrictGenerationZeroReleaseStateOnCoordinatorResume(t *testing.T) {
	input, config := testInputAndConfig(t)
	if _, err := applyWithConfig(context.Background(), input, config); err != nil {
		t.Fatal(err)
	}
	advanced, err := setup.SealReleaseState(setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 1,
		Candidate: &setup.CandidateRelease{Revision: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", ManifestSHA256: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			SchemaMin: 1, SchemaMax: 1, PreparedAt: time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC), OperationID: testReleaseOperationID, Phase: setup.CandidatePhasePrepared}})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := setup.MarshalReleaseState(advanced)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeFixture(config, input.Installation.ReleaseStateFile, encoded, authorityFileMode); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(input.Installation.ReleaseStateFile)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := applyWithConfig(context.Background(), input, config); !errors.Is(err, ErrConflict) {
		t.Fatalf("strict apply after advanced state error = %v, want ErrConflict", err)
	}
	after, err := os.ReadFile(input.Installation.ReleaseStateFile)
	if err != nil || !bytes.Equal(after, before) {
		t.Fatalf("strict apply changed advanced state: read=%v equal=%v", err, bytes.Equal(after, before))
	}
}

func TestApplyResumesAfterPartialInitialWrite(t *testing.T) {
	input, config := testInputAndConfig(t)
	targets, err := canonicalTargets(input, config.installationPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeFixture(config, targets[0].path, targets[0].bytes, authorityFileMode); err != nil {
		t.Fatal(err)
	}
	result, err := applyWithConfig(context.Background(), input, config)
	if err != nil {
		t.Fatalf("resume applyWithConfig() error = %v", err)
	}
	if result != (Result{Installation: StatusUnchanged, ReleaseState: StatusCreated, LocalRoots: StatusCreated}) {
		t.Fatalf("resume result = %#v", result)
	}
}

func TestApplyResumesAfterCreatedDirectorySyncFailure(t *testing.T) {
	input, config := testInputAndConfig(t)
	// testInputAndConfig pre-creates the private lock parent, so this injected
	// failure is the first authority-parent durability sync, not lock setup.
	config.syncDirectory = func(int) error { return errors.New("injected") }

	_, err := applyWithConfig(context.Background(), input, config)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("applyWithConfig() error = %v, want unavailable", err)
	}
	if _, statErr := os.Lstat(config.installationPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("authority appeared before directory durability: %v", statErr)
	}

	config.syncDirectory = unix.Fsync
	result, err := applyWithConfig(context.Background(), input, config)
	if err != nil {
		t.Fatalf("resumed applyWithConfig() error = %v", err)
	}
	if result != (Result{Installation: StatusCreated, ReleaseState: StatusCreated, LocalRoots: StatusCreated}) {
		t.Fatalf("resumed result = %#v", result)
	}
}

func TestApplyCreatesPrivateLockDirectory(t *testing.T) {
	input, config := testInputAndConfig(t)
	runtimeRoot := filepath.Join(config.anchor, "run")
	if err := os.Mkdir(runtimeRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	config.lockPath = filepath.Join(runtimeRoot, "carlina-gallery", "setup.lock")

	if _, err := applyWithConfig(context.Background(), input, config); err != nil {
		t.Fatalf("applyWithConfig() error = %v", err)
	}
	parentInfo, err := os.Stat(filepath.Dir(config.lockPath))
	if err != nil {
		t.Fatal(err)
	}
	parentStat, ok := parentInfo.Sys().(*syscall.Stat_t)
	if !ok || !parentInfo.IsDir() || parentInfo.Mode().Perm() != privateDirectoryMode ||
		int(parentStat.Uid) != config.owner.uid || int(parentStat.Gid) != config.owner.gid {
		t.Fatalf("lock parent metadata is not private and authority-owned")
	}
	lockInfo, err := os.Stat(config.lockPath)
	if err != nil {
		t.Fatal(err)
	}
	lockStat, ok := lockInfo.Sys().(*syscall.Stat_t)
	if !ok || !lockInfo.Mode().IsRegular() || lockInfo.Mode().Perm() != authorityFileMode ||
		int(lockStat.Uid) != config.owner.uid || int(lockStat.Gid) != config.owner.gid {
		t.Fatalf("lock metadata is not private and authority-owned")
	}
}

func TestApplyLockTimeoutAndCancellation(t *testing.T) {
	input, config := testInputAndConfig(t)
	lock := holdTestLock(t, config)
	defer func() { _ = lock.Close() }()

	timeout, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err := applyWithConfig(timeout, input, config)
	if !errors.Is(err, ErrLockUnavailable) {
		t.Fatalf("timeout applyWithConfig() error = %v", err)
	}
	canceled, stop := context.WithCancel(context.Background())
	stop()
	_, err = applyWithConfig(canceled, input, config)
	if !errors.Is(err, ErrLockUnavailable) {
		t.Fatalf("cancelled applyWithConfig() error = %v", err)
	}
}

func TestApplyRejectsUnsafeExistingNodes(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, input Input, config applyConfig)
	}{
		{
			name: "symlink final file",
			setup: func(t *testing.T, input Input, config applyConfig) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(config.installationPath), configurationDirectoryMode); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(filepath.Dir(config.installationPath), configurationDirectoryMode); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("other", config.installationPath); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "fifo final file",
			setup: func(t *testing.T, input Input, config applyConfig) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(config.installationPath), configurationDirectoryMode); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(filepath.Dir(config.installationPath), configurationDirectoryMode); err != nil {
					t.Fatal(err)
				}
				if err := unix.Mkfifo(config.installationPath, authorityFileMode); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "symlink ancestor",
			setup: func(t *testing.T, input Input, config applyConfig) {
				t.Helper()
				outside := filepath.Join(config.anchor, "outside")
				if err := os.Mkdir(outside, privateDirectoryMode); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, filepath.Join(config.anchor, "etc")); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			input, config := testInputAndConfig(t)
			test.setup(t, input, config)
			_, err := applyWithConfig(context.Background(), input, config)
			if !errors.Is(err, ErrUnsafe) {
				t.Fatalf("applyWithConfig() error = %v, want unsafe", err)
			}
		})
	}
}

func TestApplyAcceptsIntendedParentModesAndRejectsWrongModes(t *testing.T) {
	t.Run("accepts intended final parent modes", func(t *testing.T) {
		input, config := testInputAndConfig(t)
		for _, directory := range []struct {
			path string
			mode os.FileMode
		}{
			{path: filepath.Dir(config.installationPath), mode: configurationDirectoryMode},
			{path: filepath.Dir(input.Installation.ReleaseStateFile), mode: privateDirectoryMode},
			{path: filepath.Dir(config.lockPath), mode: privateDirectoryMode},
		} {
			if err := os.MkdirAll(directory.path, directory.mode); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(directory.path, directory.mode); err != nil {
				t.Fatal(err)
			}
		}
		result, err := applyWithConfig(context.Background(), input, config)
		if err != nil {
			t.Fatalf("applyWithConfig() error = %v", err)
		}
		if result != (Result{Installation: StatusCreated, ReleaseState: StatusCreated, LocalRoots: StatusCreated}) {
			t.Fatalf("result = %#v", result)
		}
		result, err = applyWithConfig(context.Background(), input, config)
		if err != nil {
			t.Fatalf("exact rerun error = %v", err)
		}
		if result != (Result{Installation: StatusUnchanged, ReleaseState: StatusUnchanged, LocalRoots: StatusUnchanged}) {
			t.Fatalf("exact rerun result = %#v", result)
		}
	})
	for _, test := range []struct {
		name string
		path func(Input, applyConfig) string
		mode os.FileMode
	}{
		{
			name: "configuration parent is private instead of traversable",
			path: func(_ Input, config applyConfig) string { return filepath.Dir(config.installationPath) },
			mode: privateDirectoryMode,
		},
		{
			name: "recovery parent is traversable instead of private",
			path: func(input Input, _ applyConfig) string { return filepath.Dir(input.Installation.ReleaseStateFile) },
			mode: configurationDirectoryMode,
		},
		{
			name: "lock parent is traversable instead of private",
			path: func(_ Input, config applyConfig) string { return filepath.Dir(config.lockPath) },
			mode: configurationDirectoryMode,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			input, config := testInputAndConfig(t)
			path := test.path(input, config)
			if err := os.MkdirAll(path, test.mode); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, test.mode); err != nil {
				t.Fatal(err)
			}
			_, err := applyWithConfig(context.Background(), input, config)
			if !errors.Is(err, ErrUnsafe) {
				t.Fatalf("applyWithConfig() error = %v, want unsafe", err)
			}
		})
	}
}

func TestApplyRejectsOwnerProblems(t *testing.T) {
	t.Run("existing file metadata", func(t *testing.T) {
		input, config := testInputAndConfig(t)
		bytes, err := setup.MarshalInstallationDocument(input.Installation)
		if err != nil {
			t.Fatal(err)
		}
		if err := writeFixture(config, config.installationPath, bytes, 0o644); err != nil {
			t.Fatal(err)
		}
		_, err = applyWithConfig(context.Background(), input, config)
		if !errors.Is(err, ErrConflict) {
			t.Fatalf("applyWithConfig() error = %v, want conflict", err)
		}
	})
	t.Run("wrong owner ancestor", func(t *testing.T) {
		input, config := testInputAndConfig(t)
		config.owner.uid++
		_, err := applyWithConfig(context.Background(), input, config)
		if !errors.Is(err, ErrUnsafe) {
			t.Fatalf("applyWithConfig() error = %v, want unsafe", err)
		}
	})
	t.Run("shared writable ancestor", func(t *testing.T) {
		input, config := testInputAndConfig(t)
		ancestor := filepath.Join(config.anchor, "etc")
		if err := os.Mkdir(ancestor, privateDirectoryMode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(ancestor, 0o777); err != nil {
			t.Fatal(err)
		}
		_, err := applyWithConfig(context.Background(), input, config)
		if !errors.Is(err, ErrUnsafe) {
			t.Fatalf("applyWithConfig() error = %v, want unsafe", err)
		}
	})
}

func TestApplyWriteFailureSeams(t *testing.T) {
	tests := []struct {
		name   string
		adjust func(*applyConfig)
		want   error
		check  func(t *testing.T, input Input, config applyConfig)
	}{
		{
			name: "file fsync",
			adjust: func(config *applyConfig) {
				config.syncFile = func(int) error { return errors.New("injected") }
			},
			want: ErrUnavailable,
			check: func(t *testing.T, _ Input, config applyConfig) {
				t.Helper()
				if _, err := os.Lstat(config.installationPath); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("file appeared after failed file fsync: %v", err)
				}
			},
		},
		{
			name: "no replace collision",
			adjust: func(config *applyConfig) {
				config.renameNoReplace = func(int, string, int, string) error { return unix.EEXIST }
			},
			want: ErrConflict,
			check: func(t *testing.T, _ Input, config applyConfig) {
				t.Helper()
				if _, err := os.Lstat(config.installationPath); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("file appeared after no-replace collision: %v", err)
				}
			},
		},
		{
			name: "rename failure",
			adjust: func(config *applyConfig) {
				config.renameNoReplace = func(int, string, int, string) error { return unix.EIO }
			},
			want: ErrUnavailable,
			check: func(t *testing.T, _ Input, config applyConfig) {
				t.Helper()
				if _, err := os.Lstat(config.installationPath); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("file appeared after failed rename: %v", err)
				}
			},
		},
		{
			name: "directory fsync then resume",
			adjust: func(config *applyConfig) {
				config.syncDirectory = func(int) error { return errors.New("injected") }
			},
			want: ErrUnavailable,
			check: func(t *testing.T, _ Input, config applyConfig) {
				t.Helper()
				if _, err := os.Lstat(config.installationPath); err != nil {
					t.Fatalf("renamed file missing after directory fsync error: %v", err)
				}
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			input, config := testInputAndConfig(t)
			if test.name == "directory fsync then resume" {
				targets, targetErr := canonicalTargets(input, config.installationPath)
				if targetErr != nil {
					t.Fatal(targetErr)
				}
				for _, target := range targets {
					contract := targetParentContract(target, config)
					if mkdirErr := os.MkdirAll(filepath.Dir(target.path), os.FileMode(contract.mode)); mkdirErr != nil {
						t.Fatal(mkdirErr)
					}
					if chmodErr := os.Chmod(filepath.Dir(target.path), os.FileMode(contract.mode)); chmodErr != nil {
						t.Fatal(chmodErr)
					}
				}
			}
			test.adjust(&config)
			_, err := applyWithConfig(context.Background(), input, config)
			if !errors.Is(err, test.want) {
				t.Fatalf("applyWithConfig() error = %v, want %v", err, test.want)
			}
			test.check(t, input, config)
			if test.name == "directory fsync then resume" {
				config.syncDirectory = unix.Fsync
				result, resumeErr := applyWithConfig(context.Background(), input, config)
				if resumeErr != nil || result != (Result{Installation: StatusUnchanged, ReleaseState: StatusCreated, LocalRoots: StatusCreated}) {
					t.Fatalf("resume after directory fsync result=%#v err=%v", result, resumeErr)
				}
			}
		})
	}
}

func TestApplyRejectsInvalidInitialAuthorityBeforeMutation(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Input)
	}{
		{
			name:   "stale installation digest",
			mutate: func(input *Input) { input.Installation.PublicOrigin = "https://other.example.test" },
		},
		{
			name: "release generation not zero",
			mutate: func(input *Input) {
				input.ReleaseState.Generation = 1
			},
		},
		{
			name: "local roots not genesis",
			mutate: func(input *Input) {
				input.LocalRootManifest.Generation = 1
				input.LocalRootManifest.Roots = []setup.LocalRootEntry{{ID: "photos", Label: "Photos", HostPath: "/photos"}}
				sealed, err := setup.SealLocalRootManifestDocument(input.LocalRootManifest)
				if err != nil {
					panic(err)
				}
				input.LocalRootManifest = sealed
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			input, config := testInputAndConfig(t)
			test.mutate(&input)
			_, err := applyWithConfig(context.Background(), input, config)
			if !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("applyWithConfig() error = %v, want invalid", err)
			}
			for _, path := range []string{config.installationPath, input.Installation.ReleaseStateFile, input.Installation.LocalRootManifestFile, config.lockPath} {
				if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("mutation created %q: %v", path, statErr)
				}
			}
		})
	}
}

func testInputAndConfig(t *testing.T) (Input, applyConfig) {
	t.Helper()
	return testInputAndConfigAt(t, t.TempDir())
}

func testInputAndConfigAt(t *testing.T, anchor string) (Input, applyConfig) {
	t.Helper()
	config := applyConfig{
		installationPath: filepath.Join(anchor, "etc", "carlina-gallery", "setup.json"),
		lockPath:         filepath.Join(anchor, "lock", "setup.lock"),
		anchor:           anchor,
		owner:            owner{uid: os.Geteuid(), gid: os.Getegid()},
		syncFile:         unix.Fsync,
		syncDirectory:    unix.Fsync,
		renameNoReplace:  renameNoReplace,
		now:              time.Now,
	}
	if err := os.Mkdir(filepath.Join(anchor, "lock"), privateDirectoryMode); err != nil {
		t.Fatal(err)
	}
	document := setup.InstallationDocument{
		Version: setup.InstallationDocumentVersion, Profile: setup.ProfileUbuntu2404,
		MapProfile:  "disabled",
		ServiceUser: "nc-gallery", ServiceGroup: "nc-gallery",
		PostgreSQLCluster: "16/main", PostgreSQLRole: "nc-gallery", PostgreSQLDatabase: "carlina_gallery",
		ReleaseRoot: filepath.Join(anchor, "releases"), ReleaseTrustKeyID: "release-test",
		ReleaseStateFile: filepath.Join(anchor, "recovery", "release-state.json"),
		DataRoot:         filepath.Join(anchor, "data"), ManagedOriginalsRoot: filepath.Join(anchor, "data", "managed-originals"),
		DerivativesRoot: filepath.Join(anchor, "data", "derivatives"), StagingRoot: filepath.Join(anchor, "data", "staging"),
		QuarantineRoot: filepath.Join(anchor, "data", "quarantine"), BackupRoot: filepath.Join(anchor, "data", "backups"),
		PublicOrigin: "https://gallery.example.test", ListenOrigin: "http://127.0.0.1:8080",
		AllowedNextcloudOrigins: []string{"https://cloud.example.test"},
		LocalRootManifestFile:   filepath.Join(anchor, "etc", "carlina-gallery", "local-roots.json"),
		ActiveKeyID:             "active.key-1", ActiveKeyFile: filepath.Join(anchor, "keys", "active.key"),
		PreviousKeyManifestFile: filepath.Join(anchor, "keys", "previous-keys.json"), EnvironmentFile: filepath.Join(anchor, "etc", "environment"),
		UnitDirectory: filepath.Join(anchor, "units"), CurrentReleaseLink: filepath.Join(anchor, "current"),
		MediaStackRoot: filepath.Join(anchor, "media"), RecoveryDirectory: filepath.Join(anchor, "recovery"),
	}
	sealedInstallation, err := setup.SealInstallationDocument(document)
	if err != nil {
		t.Fatalf("SealInstallationDocument() error = %v", err)
	}
	state, err := setup.SealReleaseState(setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 0})
	if err != nil {
		t.Fatalf("SealReleaseState() error = %v", err)
	}
	manifest, err := setup.SealLocalRootManifestDocument(setup.LocalRootManifestDocument{
		Version: setup.LocalRootManifestDocumentVersion, Generation: 0, Roots: []setup.LocalRootEntry{},
	})
	if err != nil {
		t.Fatalf("SealLocalRootManifestDocument() error = %v", err)
	}
	return Input{Installation: sealedInstallation, ReleaseState: state, LocalRootManifest: manifest}, config
}

func writeFixture(config applyConfig, path string, contents []byte, mode os.FileMode) error {
	if !validPathWithinAnchor(path, config.anchor) {
		return ErrUnsafe
	}
	parentMode := os.FileMode(privateDirectoryMode)
	if filepath.Dir(path) == filepath.Dir(config.installationPath) {
		parentMode = os.FileMode(configurationDirectoryMode)
	}
	if err := os.MkdirAll(filepath.Dir(path), parentMode); err != nil {
		return err
	}
	if err := os.Chmod(filepath.Dir(path), parentMode); err != nil {
		return err
	}
	return os.WriteFile(path, contents, mode)
}

func expectedAuthorityParentMode(t *testing.T, path string, targets []target, config applyConfig) os.FileMode {
	t.Helper()
	for _, item := range targets {
		if filepath.Dir(item.path) == path {
			return os.FileMode(targetParentContract(item, config).mode)
		}
	}
	t.Fatalf("unrecognized authority parent %q", path)
	return 0
}

func holdTestLock(t *testing.T, config applyConfig) *os.File {
	t.Helper()
	file, err := os.OpenFile(config.lockPath, os.O_RDWR|os.O_CREATE, authorityFileMode)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Chmod(authorityFileMode); err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	return file
}
