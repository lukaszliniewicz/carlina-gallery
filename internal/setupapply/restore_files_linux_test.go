//go:build linux

package setupapply

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

type restoreManagedFilesFixture struct {
	plan      InitialPlan
	publisher releasePublisherConfig
	backup    authenticatedBackup
	service   userObservation
}

func TestRestoreManagedOriginalsPromotesCleanHostAndReruns(t *testing.T) {
	fixture := newRestoreManagedFilesFixture(t, map[string]string{"album/photo.raw": "restored\n"})
	stagePath := fixture.stagePath()
	currentPath := fixture.plan.Authority.Installation.ManagedOriginalsRoot
	retainedPath := fixture.retainedPath()

	prepared, err := prepareCleanRestoreManagedOriginals(context.Background(), fixture.backup, fixture.publisher)
	if err != nil {
		t.Fatalf("prepare clean managed originals: %v", err)
	}
	assertRestoreManagedContents(t, stagePath, map[string]string{"album/photo.raw": "restored\n"}, fixture.service)
	if err := promoteCleanRestoreManagedOriginals(context.Background(), fixture.backup, prepared, fixture.publisher); err != nil {
		t.Fatalf("promote clean managed originals: %v", err)
	}
	assertRestoreManagedContents(t, currentPath, map[string]string{"album/photo.raw": "restored\n"}, fixture.service)
	assertRestoreManagedMissing(t, stagePath)
	assertRestoreManagedMissing(t, retainedPath)

	// A complete clean-host restore has no retained tree. Preparation and
	// promotion must recognise that exact manifest-bound final topology instead
	// of trying to create one on a subsequent invocation.
	prepared, err = prepareCleanRestoreManagedOriginals(context.Background(), fixture.backup, fixture.publisher)
	if err != nil {
		t.Fatalf("prepare clean managed originals rerun: %v", err)
	}
	if err := promoteCleanRestoreManagedOriginals(context.Background(), fixture.backup, prepared, fixture.publisher); err != nil {
		t.Fatalf("promote clean managed originals rerun: %v", err)
	}
	assertRestoreManagedContents(t, currentPath, map[string]string{"album/photo.raw": "restored\n"}, fixture.service)
	assertRestoreManagedMissing(t, stagePath)
	assertRestoreManagedMissing(t, retainedPath)
}

func TestRestoreManagedOriginalsCleanHostRenameAndFsyncAmbiguitiesRerun(t *testing.T) {
	for _, test := range []struct {
		name   string
		inject func(*restoreManagedFilesFixture) func()
	}{
		{
			name: "rename reports after success",
			inject: func(fixture *restoreManagedFilesFixture) func() {
				original := fixture.publisher.renameReplace
				fixture.publisher.renameReplace = func(oldDirectory int, oldName string, newDirectory int, newName string) error {
					if err := original(oldDirectory, oldName, newDirectory, newName); err != nil {
						return err
					}
					return unix.EIO
				}
				return func() { fixture.publisher.renameReplace = original }
			},
		},
		{
			name: "parent fsync reports after rename",
			inject: func(fixture *restoreManagedFilesFixture) func() {
				originalRename := fixture.publisher.renameReplace
				originalSync := fixture.publisher.syncDirectory
				renamed := false
				failed := false
				fixture.publisher.renameReplace = func(oldDirectory int, oldName string, newDirectory int, newName string) error {
					if err := originalRename(oldDirectory, oldName, newDirectory, newName); err != nil {
						return err
					}
					renamed = true
					return nil
				}
				fixture.publisher.syncDirectory = func(fd int) error {
					if renamed && !failed {
						failed = true
						return unix.EIO
					}
					return originalSync(fd)
				}
				return func() {
					fixture.publisher.renameReplace = originalRename
					fixture.publisher.syncDirectory = originalSync
				}
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newRestoreManagedFilesFixture(t, map[string]string{"album/photo.raw": "restored\n"})
			prepared, err := prepareCleanRestoreManagedOriginals(context.Background(), fixture.backup, fixture.publisher)
			if err != nil {
				t.Fatalf("prepare clean managed originals: %v", err)
			}
			restore := test.inject(&fixture)
			err = promoteCleanRestoreManagedOriginals(context.Background(), fixture.backup, prepared, fixture.publisher)
			restore()
			if !errors.Is(err, ErrRestorePending) {
				t.Fatalf("ambiguous clean promotion error = %v, want pending", err)
			}
			assertRestoreManagedContents(t, fixture.plan.Authority.Installation.ManagedOriginalsRoot,
				map[string]string{"album/photo.raw": "restored\n"}, fixture.service)
			assertRestoreManagedMissing(t, fixture.stagePath())
			assertRestoreManagedMissing(t, fixture.retainedPath())

			prepared, err = prepareCleanRestoreManagedOriginals(context.Background(), fixture.backup, fixture.publisher)
			if err != nil {
				t.Fatalf("prepare after ambiguous clean promotion: %v", err)
			}
			if err := promoteCleanRestoreManagedOriginals(context.Background(), fixture.backup, prepared, fixture.publisher); err != nil {
				t.Fatalf("promote after ambiguous clean promotion: %v", err)
			}
			assertRestoreManagedContents(t, fixture.plan.Authority.Installation.ManagedOriginalsRoot,
				map[string]string{"album/photo.raw": "restored\n"}, fixture.service)
			assertRestoreManagedMissing(t, fixture.stagePath())
			assertRestoreManagedMissing(t, fixture.retainedPath())
		})
	}
}

func TestRestoreManagedOriginalsCleanHostSupportsEmptyInventory(t *testing.T) {
	fixture := newRestoreManagedFilesFixture(t, nil)
	prepared, err := prepareCleanRestoreManagedOriginals(context.Background(), fixture.backup, fixture.publisher)
	if err != nil {
		t.Fatalf("prepare empty clean managed originals: %v", err)
	}
	if err := promoteCleanRestoreManagedOriginals(context.Background(), fixture.backup, prepared, fixture.publisher); err != nil {
		t.Fatalf("promote empty clean managed originals: %v", err)
	}
	assertRestoreManagedContents(t, fixture.plan.Authority.Installation.ManagedOriginalsRoot, nil, fixture.service)
	assertRestoreManagedMissing(t, fixture.stagePath())
	assertRestoreManagedMissing(t, fixture.retainedPath())
}

func TestRestoreManagedOriginalsCleanHostReplacesPristineConvergedPlaceholder(t *testing.T) {
	fixture := newRestoreManagedFilesFixture(t, map[string]string{"album/photo.raw": "restored\n"})
	placeholder := fixture.plan.Authority.Installation.ManagedOriginalsRoot
	if err := makeOwnedDirectory(placeholder, dataChildMode, fixture.service.UID, fixture.service.GID); err != nil {
		t.Fatal(err)
	}
	prepared, err := prepareCleanRestoreManagedOriginals(context.Background(), fixture.backup, fixture.publisher)
	if err != nil {
		t.Fatalf("prepare clean placeholder: %v", err)
	}
	assertRestoreManagedContents(t, fixture.stagePath(), map[string]string{"album/photo.raw": "restored\n"}, fixture.service)
	if err := promoteCleanRestoreManagedOriginals(context.Background(), fixture.backup, prepared, fixture.publisher); err != nil {
		t.Fatalf("promote clean placeholder: %v", err)
	}
	assertRestoreManagedContents(t, placeholder, map[string]string{"album/photo.raw": "restored\n"}, fixture.service)
	assertRestoreManagedMissing(t, fixture.stagePath())
	assertRestoreManagedMissing(t, fixture.retainedPath())
}

func TestRestoreManagedOriginalsInstalledWrappersRejectExternalCleanTopologies(t *testing.T) {
	t.Run("stage only", func(t *testing.T) {
		fixture := newRestoreManagedFilesFixture(t, map[string]string{"album/photo.raw": "restored\n"})
		prepared, err := prepareCleanRestoreManagedOriginals(context.Background(), fixture.backup, fixture.publisher)
		if err != nil {
			t.Fatalf("prepare clean stage: %v", err)
		}
		if err := promoteRestoreManagedOriginals(context.Background(), fixture.backup, prepared, fixture.publisher); !errors.Is(err, ErrRestoreConflict) {
			t.Fatalf("installed promotion accepted external clean stage: %v", err)
		}
		if _, err := prepareRestoreManagedOriginals(context.Background(), fixture.backup, fixture.publisher); !errors.Is(err, ErrRestoreConflict) {
			t.Fatalf("installed wrapper accepted external clean stage: %v", err)
		}
	})
	t.Run("current only", func(t *testing.T) {
		fixture := newRestoreManagedFilesFixture(t, map[string]string{"album/photo.raw": "restored\n"})
		prepared, err := prepareCleanRestoreManagedOriginals(context.Background(), fixture.backup, fixture.publisher)
		if err != nil {
			t.Fatalf("prepare clean current: %v", err)
		}
		if err := promoteCleanRestoreManagedOriginals(context.Background(), fixture.backup, prepared, fixture.publisher); err != nil {
			t.Fatalf("promote clean current: %v", err)
		}
		prepared, err = prepareCleanRestoreManagedOriginals(context.Background(), fixture.backup, fixture.publisher)
		if err != nil {
			t.Fatalf("prepare completed clean current: %v", err)
		}
		if err := promoteRestoreManagedOriginals(context.Background(), fixture.backup, prepared, fixture.publisher); !errors.Is(err, ErrRestoreConflict) {
			t.Fatalf("installed promotion accepted external clean current: %v", err)
		}
		if _, err := prepareRestoreManagedOriginals(context.Background(), fixture.backup, fixture.publisher); !errors.Is(err, ErrRestoreConflict) {
			t.Fatalf("installed wrapper accepted external clean current: %v", err)
		}
	})
}

func TestRestoreManagedOriginalsCleanHostRejectsMutatedStageAndUnsafeTopologies(t *testing.T) {
	t.Run("mutated prepared stage", func(t *testing.T) {
		fixture := newRestoreManagedFilesFixture(t, map[string]string{"album/photo.raw": "restored\n"})
		prepared, err := prepareCleanRestoreManagedOriginals(context.Background(), fixture.backup, fixture.publisher)
		if err != nil {
			t.Fatalf("prepare clean managed originals: %v", err)
		}
		if err := os.WriteFile(filepath.Join(fixture.stagePath(), "album", "photo.raw"), []byte("tampered\n"), backupPayloadMode); err != nil {
			t.Fatal(err)
		}
		if err := promoteCleanRestoreManagedOriginals(context.Background(), fixture.backup, prepared, fixture.publisher); !errors.Is(err, ErrRestoreConflict) {
			t.Fatalf("mutated stage promotion error = %v, want conflict", err)
		}
		assertRestoreManagedMissing(t, fixture.plan.Authority.Installation.ManagedOriginalsRoot)
		assertRestoreManagedMissing(t, fixture.retainedPath())
	})

	for _, test := range []struct {
		name  string
		shape func(*testing.T, restoreManagedFilesFixture)
	}{
		{
			name: "retained only",
			shape: func(t *testing.T, fixture restoreManagedFilesFixture) {
				writeRestoreManagedTree(t, fixture.retainedPath(), fixture.service, nil)
			},
		},
		{
			name: "current stage and retained",
			shape: func(t *testing.T, fixture restoreManagedFilesFixture) {
				writeRestoreManagedTree(t, fixture.plan.Authority.Installation.ManagedOriginalsRoot, fixture.service, nil)
				writeRestoreManagedTree(t, fixture.stagePath(), fixture.service, nil)
				writeRestoreManagedTree(t, fixture.retainedPath(), fixture.service, nil)
			},
		},
		{
			name: "stage symlink",
			shape: func(t *testing.T, fixture restoreManagedFilesFixture) {
				if err := os.Symlink(fixture.plan.Authority.Installation.DataRoot, fixture.stagePath()); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "current metadata mismatch",
			shape: func(t *testing.T, fixture restoreManagedFilesFixture) {
				if err := os.Mkdir(fixture.plan.Authority.Installation.ManagedOriginalsRoot, 0o755); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "nonempty converged placeholder",
			shape: func(t *testing.T, fixture restoreManagedFilesFixture) {
				writeRestoreManagedTree(t, fixture.plan.Authority.Installation.ManagedOriginalsRoot, fixture.service, nil)
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newRestoreManagedFilesFixture(t, map[string]string{"album/photo.raw": "restored\n"})
			test.shape(t, fixture)
			prepared, err := prepareCleanRestoreManagedOriginals(context.Background(), fixture.backup, fixture.publisher)
			prepared.close()
			if !errors.Is(err, ErrRestoreConflict) {
				t.Fatalf("unsafe clean topology error = %v, want conflict", err)
			}
		})
	}
}

func TestRestoreManagedOriginalsInstalledHostRetainsLiveTree(t *testing.T) {
	fixture := newRestoreManagedFilesFixture(t, map[string]string{"album/photo.raw": "restored\n"})
	fixture.backup.rootPath = filepath.Join(fixture.plan.Authority.Installation.DataRoot, "backups", "backup-"+testBackupID)
	writeRestoreManagedTree(t, fixture.plan.Authority.Installation.ManagedOriginalsRoot, fixture.service,
		map[string]string{"album/photo.raw": "live\n"})

	prepared, err := prepareRestoreManagedOriginals(context.Background(), fixture.backup, fixture.publisher)
	if err != nil {
		t.Fatalf("prepare installed-host managed originals: %v", err)
	}
	if err := promoteRestoreManagedOriginals(context.Background(), fixture.backup, prepared, fixture.publisher); err != nil {
		t.Fatalf("promote installed-host managed originals: %v", err)
	}
	assertRestoreManagedContents(t, fixture.plan.Authority.Installation.ManagedOriginalsRoot,
		map[string]string{"album/photo.raw": "restored\n"}, fixture.service)
	assertRestoreManagedContents(t, fixture.retainedPath(), map[string]string{"album/photo.raw": "live\n"}, fixture.service)
	assertRestoreManagedMissing(t, fixture.stagePath())

	prepared, err = prepareRestoreManagedOriginals(context.Background(), fixture.backup, fixture.publisher)
	if err != nil {
		t.Fatalf("prepare installed-host rerun: %v", err)
	}
	if err := promoteRestoreManagedOriginals(context.Background(), fixture.backup, prepared, fixture.publisher); err != nil {
		t.Fatalf("promote installed-host rerun: %v", err)
	}
	assertRestoreManagedContents(t, fixture.retainedPath(), map[string]string{"album/photo.raw": "live\n"}, fixture.service)
}

func newRestoreManagedFilesFixture(t *testing.T, files map[string]string) restoreManagedFilesFixture {
	t.Helper()
	plan, publisher, _, _, _ := newReleasePublisherFixture(t)
	service := userObservation{Exists: true, UID: os.Geteuid(), GID: os.Getegid()}
	document := plan.Authority.Installation
	if err := makeOwnedDirectory(document.DataRoot, dataRootMode, publisher.root.uid, service.GID); err != nil {
		t.Fatal(err)
	}

	sourceRoot := filepath.Join(publisher.anchor, "restore-managed-source")
	if err := os.Mkdir(sourceRoot, backupDirectoryMode); err != nil {
		t.Fatal(err)
	}
	entries := make([]BackupFile, 0, len(files))
	for relative, contents := range files {
		backupPath := pathJoinRestoreManaged("managed-originals", relative)
		if err := os.MkdirAll(filepath.Dir(filepath.Join(sourceRoot, filepath.FromSlash(backupPath))), backupDirectoryMode); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sourceRoot, filepath.FromSlash(backupPath)), []byte(contents), backupPayloadMode); err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256([]byte(contents))
		entries = append(entries, BackupFile{Path: backupPath, Class: BackupFileManagedOriginal, Mode: backupPayloadMode,
			Length: int64(len(contents)), SHA256: hex.EncodeToString(digest[:])})
	}
	sort.Slice(entries, func(first, second int) bool { return entries[first].Path < entries[second].Path })
	source, err := unix.Open(sourceRoot, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(source) })
	return restoreManagedFilesFixture{plan: plan, publisher: publisher, service: service, backup: authenticatedBackup{
		manifest: BackupManifest{BackupID: testBackupID, RestoreProtocol: backupRestoreProtocol, Files: entries}, root: source, rootPath: sourceRoot,
		plan: plan, service: service,
	}}
}

func (fixture restoreManagedFilesFixture) stagePath() string {
	return filepath.Join(fixture.plan.Authority.Installation.DataRoot,
		".managed-originals.restore-"+strings.ReplaceAll(fixture.backup.manifest.BackupID, "-", ""))
}

func (fixture restoreManagedFilesFixture) retainedPath() string {
	return filepath.Join(fixture.plan.Authority.Installation.DataRoot,
		"managed-originals.retained-"+strings.ReplaceAll(fixture.backup.manifest.BackupID, "-", ""))
}

func writeRestoreManagedTree(t *testing.T, root string, service userObservation, files map[string]string) {
	t.Helper()
	if err := makeOwnedDirectory(root, dataChildMode, service.UID, service.GID); err != nil {
		t.Fatal(err)
	}
	if err := makeOwnedDirectory(filepath.Join(root, ".staging"), dataChildMode, service.UID, service.GID); err != nil {
		t.Fatal(err)
	}
	for relative, contents := range files {
		parent := filepath.Dir(filepath.Join(root, filepath.FromSlash(relative)))
		if parent != root {
			if err := os.MkdirAll(parent, dataChildMode); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(parent, dataChildMode); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(relative)), []byte(contents), backupPayloadMode); err != nil {
			t.Fatal(err)
		}
	}
}

func assertRestoreManagedContents(t *testing.T, root string, files map[string]string, service userObservation) {
	t.Helper()
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || info.Mode().Perm() != dataChildMode {
		t.Fatalf("managed root %q metadata=%#v error=%v", root, info, err)
	}
	staging, err := os.Lstat(filepath.Join(root, ".staging"))
	if err != nil || !staging.IsDir() || staging.Mode().Perm() != dataChildMode {
		t.Fatalf("managed staging %q metadata=%#v error=%v", root, staging, err)
	}
	for relative, want := range files {
		contents, readErr := os.ReadFile(filepath.Join(root, filepath.FromSlash(relative)))
		if readErr != nil || string(contents) != want {
			t.Fatalf("managed file %q contents=%q error=%v, want %q", relative, contents, readErr, want)
		}
	}
	rootFD, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(rootFD) //nolint:errcheck
	manifest := make([]BackupFile, 0, len(files))
	for relative, contents := range files {
		digest := sha256.Sum256([]byte(contents))
		manifest = append(manifest, BackupFile{Path: "managed-originals/" + relative, Class: BackupFileManagedOriginal,
			Length: int64(len(contents)), SHA256: hex.EncodeToString(digest[:])})
	}
	if err := verifyRestoreManagedTree(context.Background(), rootFD, manifest, service, true); err != nil {
		t.Fatalf("managed tree %q verification: %v", root, err)
	}
}

func assertRestoreManagedMissing(t *testing.T, value string) {
	t.Helper()
	if _, err := os.Lstat(value); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("managed path %q exists or could not be inspected: %v", value, err)
	}
}

func pathJoinRestoreManaged(prefix, relative string) string {
	return prefix + "/" + strings.TrimPrefix(filepath.ToSlash(relative), "/")
}
