//go:build linux

package setupapply

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

type cleanRestoreAuthorityFixture struct {
	cleanRestoreAdmissionFixture
	config  cleanRestoreAuthorityConfig
	service userObservation
}

func TestBootstrapCleanRestoreAuthorityPersistsAndResumesExactAuthorityAndKeys(t *testing.T) {
	for _, includePrevious := range []bool{false, true} {
		t.Run(map[bool]string{false: "active only", true: "active plus previous"}[includePrevious], func(t *testing.T) {
			fixture := newCleanRestoreAuthorityFixture(t, includePrevious)
			if err := bootstrapCleanRestoreAuthorityWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, fixture.config); err != nil {
				t.Fatalf("bootstrap error = %v", err)
			}
			assertCleanRestoreAuthorityFixture(t, fixture)

			if err := bootstrapCleanRestoreAuthorityWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, fixture.config); err != nil {
				t.Fatalf("exact rerun error = %v", err)
			}
			assertCleanRestoreAuthorityFixture(t, fixture)
		})
	}
}

func TestBootstrapCleanRestoreAuthorityResumesAfterEveryPublicationBoundary(t *testing.T) {
	for _, test := range []struct {
		name       string
		includeOld bool
		fail       func(*cleanRestoreAuthorityConfig)
		reset      func(*cleanRestoreAuthorityConfig)
	}{
		{
			name: "marker sync", fail: func(config *cleanRestoreAuthorityConfig) {
				config.authority.syncFile = func(int) error { return errors.New("injected marker sync failure") }
			}, reset: func(config *cleanRestoreAuthorityConfig) { config.authority.syncFile = unix.Fsync },
		},
		{
			name: "setup sync", fail: func(config *cleanRestoreAuthorityConfig) {
				calls := 0
				config.authority.syncFile = func(fd int) error {
					calls++
					if calls == 2 {
						return errors.New("injected setup sync failure")
					}
					return unix.Fsync(fd)
				}
			}, reset: func(config *cleanRestoreAuthorityConfig) { config.authority.syncFile = unix.Fsync },
		},
		{
			name: "local roots sync", fail: func(config *cleanRestoreAuthorityConfig) {
				calls := 0
				config.authority.syncFile = func(fd int) error {
					calls++
					if calls == 3 {
						return errors.New("injected local-root sync failure")
					}
					return unix.Fsync(fd)
				}
			}, reset: func(config *cleanRestoreAuthorityConfig) { config.authority.syncFile = unix.Fsync },
		},
		{
			name: "active key sync", fail: func(config *cleanRestoreAuthorityConfig) {
				config.key.syncFile = func(int) error { return errors.New("injected active key sync failure") }
			}, reset: func(config *cleanRestoreAuthorityConfig) { config.key.syncFile = unix.Fsync },
		},
		{
			name: "previous key sync", includeOld: true, fail: func(config *cleanRestoreAuthorityConfig) {
				calls := 0
				config.key.syncFile = func(fd int) error {
					calls++
					if calls == 2 {
						return errors.New("injected previous key sync failure")
					}
					return unix.Fsync(fd)
				}
			}, reset: func(config *cleanRestoreAuthorityConfig) { config.key.syncFile = unix.Fsync },
		},
		{
			name: "previous-key manifest sync", includeOld: true, fail: func(config *cleanRestoreAuthorityConfig) {
				calls := 0
				config.key.syncFile = func(fd int) error {
					calls++
					if calls == 3 {
						return errors.New("injected manifest sync failure")
					}
					return unix.Fsync(fd)
				}
			}, reset: func(config *cleanRestoreAuthorityConfig) { config.key.syncFile = unix.Fsync },
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newCleanRestoreAuthorityFixture(t, test.includeOld)
			test.fail(&fixture.config)
			err := bootstrapCleanRestoreAuthorityWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, fixture.config)
			if !errors.Is(err, ErrUnavailable) {
				t.Fatalf("injected publication failure = %v, want unavailable", err)
			}
			test.reset(&fixture.config)
			if err := bootstrapCleanRestoreAuthorityWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, fixture.config); err != nil {
				t.Fatalf("resume error = %v", err)
			}
			assertCleanRestoreAuthorityFixture(t, fixture)
		})
	}
}

func TestBootstrapCleanRestoreAuthorityRejectsMarkerAndTargetConflicts(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*testing.T, cleanRestoreAuthorityFixture)
	}{
		{
			name: "marker bytes", mutate: func(t *testing.T, fixture cleanRestoreAuthorityFixture) {
				t.Helper()
				marker := cleanRestoreAuthorityMarkerPath(t, fixture)
				if err := os.MkdirAll(filepath.Dir(marker), privateDirectoryMode); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(marker, []byte("wrong"), authorityFileMode); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "marker mode", mutate: func(t *testing.T, fixture cleanRestoreAuthorityFixture) {
				t.Helper()
				marker := cleanRestoreAuthorityMarkerPath(t, fixture)
				if err := os.MkdirAll(filepath.Dir(marker), privateDirectoryMode); err != nil {
					t.Fatal(err)
				}
				bytes, err := marshalCleanRestoreAuthorityMarker(fixture.manifest)
				if err != nil || os.WriteFile(marker, bytes, 0o644) != nil {
					t.Fatalf("write marker: %v", err)
				}
			},
		},
		{
			name: "marker symlink", mutate: func(t *testing.T, fixture cleanRestoreAuthorityFixture) {
				t.Helper()
				marker := cleanRestoreAuthorityMarkerPath(t, fixture)
				if err := os.MkdirAll(filepath.Dir(marker), privateDirectoryMode); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("outside", marker); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "setup mismatch after recognized marker", mutate: func(t *testing.T, fixture cleanRestoreAuthorityFixture) {
				t.Helper()
				marker := cleanRestoreAuthorityMarkerPath(t, fixture)
				if err := os.MkdirAll(filepath.Dir(marker), privateDirectoryMode); err != nil {
					t.Fatal(err)
				}
				bytes, err := marshalCleanRestoreAuthorityMarker(fixture.manifest)
				if err != nil || os.WriteFile(marker, bytes, authorityFileMode) != nil {
					t.Fatalf("write marker: %v", err)
				}
				setupPath := fixture.config.authority.installationPath
				if err := os.MkdirAll(filepath.Dir(setupPath), configurationDirectoryMode); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(setupPath, []byte("wrong"), authorityFileMode); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newCleanRestoreAuthorityFixture(t, false)
			test.mutate(t, fixture)
			if err := bootstrapCleanRestoreAuthorityWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, fixture.config); err == nil {
				t.Fatal("conflicting marker/target was accepted")
			}
		})
	}
}

func TestBootstrapCleanRestoreAuthorityFixedMarkerRejectsDifferentBackup(t *testing.T) {
	fixture := newCleanRestoreAuthorityFixture(t, false)
	other := fixture.manifest
	other.BackupID = "6ea64d1d-aeb4-4b81-8f31-bf61a8ba0bce"
	otherBytes, err := marshalCleanRestoreAuthorityMarker(other)
	if err != nil {
		t.Fatal(err)
	}
	marker := cleanRestoreAuthorityMarkerPath(t, fixture)
	if err := os.MkdirAll(filepath.Dir(marker), privateDirectoryMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, otherBytes, authorityFileMode); err != nil {
		t.Fatal(err)
	}
	if err := bootstrapCleanRestoreAuthorityWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, fixture.config); !errors.Is(err, ErrConflict) {
		t.Fatalf("different authenticated backup marker error = %v, want conflict", err)
	}
	for _, path := range []string{fixture.config.authority.installationPath, fixture.plan.Authority.Installation.LocalRootManifestFile,
		fixture.plan.Authority.Installation.ActiveKeyFile, fixture.plan.Authority.Installation.PreviousKeyManifestFile} {
		if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("different marker mutated %q: %v", path, statErr)
		}
	}
}

func TestBootstrapCleanRestoreAuthorityFreshPreflightRejectsBeforeMarkerMutation(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*testing.T, cleanRestoreAuthorityFixture)
	}{
		{
			name: "mismatched setup", mutate: func(t *testing.T, fixture cleanRestoreAuthorityFixture) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(fixture.config.authority.installationPath), configurationDirectoryMode); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(fixture.config.authority.installationPath, []byte("not this backup"), authorityFileMode); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "mismatched active key", mutate: func(t *testing.T, fixture cleanRestoreAuthorityFixture) {
				t.Helper()
				path := fixture.plan.Authority.Installation.ActiveKeyFile
				if err := os.MkdirAll(filepath.Dir(path), configurationDirectoryMode); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, bytes.Repeat([]byte{0x65}, keyMaterialBytes), keyMaterialFileMode); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "existing data root", mutate: func(t *testing.T, fixture cleanRestoreAuthorityFixture) {
				t.Helper()
				if err := os.Mkdir(fixture.plan.Authority.Installation.DataRoot, dataRootMode); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "incompatible service identity", mutate: func(t *testing.T, fixture cleanRestoreAuthorityFixture) {
				t.Helper()
				fixture.config.identity.identity.(*fakeIdentityObserver).value = identityObservation{
					Group: groupObservation{Exists: true, GID: fixture.service.GID},
					User:  userObservation{Exists: true, UID: fixture.service.UID, GID: fixture.service.GID, Home: "/home/not-service", Shell: "/bin/sh"},
				}
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newCleanRestoreAuthorityFixture(t, false)
			test.mutate(t, fixture)
			if err := bootstrapCleanRestoreAuthorityWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, fixture.config); err == nil {
				t.Fatal("fresh preflight accepted an existing destination")
			}
			if _, err := os.Lstat(cleanRestoreAuthorityMarkerPath(t, fixture)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("fresh preflight wrote a marker: %v", err)
			}
			for _, path := range []string{fixture.plan.Authority.Installation.LocalRootManifestFile,
				fixture.plan.Authority.Installation.PreviousKeyManifestFile} {
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("fresh preflight wrote another target %q: %v", path, err)
				}
			}
		})
	}
}

func TestBootstrapCleanRestoreAuthorityAcceptsMissingServiceIdentity(t *testing.T) {
	fixture := newCleanRestoreAuthorityFixture(t, false)
	observer := fixture.config.identity.identity.(*fakeIdentityObserver)
	observer.value = identityObservation{}
	fixture.config.identity.runner = &fakeHostRunner{observer: observer, uid: fixture.service.UID, gid: fixture.service.GID}
	if err := bootstrapCleanRestoreAuthorityWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, fixture.config); err != nil {
		t.Fatalf("missing service identity bootstrap error = %v", err)
	}
	assertCleanRestoreAuthorityFixture(t, fixture)
}

func TestBootstrapCleanRestoreAuthorityRefillsRecognizedPartialAndNeverUsesKeyRandomness(t *testing.T) {
	fixture := newCleanRestoreAuthorityFixture(t, true)
	fixture.config.key.random = failingReader{}
	if err := bootstrapCleanRestoreAuthorityWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, fixture.config); err != nil {
		t.Fatalf("bootstrap unexpectedly consumed key randomness: %v", err)
	}
	if err := os.Remove(fixture.plan.Authority.Installation.ActiveKeyFile); err != nil {
		t.Fatal(err)
	}
	if err := bootstrapCleanRestoreAuthorityWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, fixture.config); err != nil {
		t.Fatalf("partial refill error = %v", err)
	}
	assertCleanRestoreAuthorityFixture(t, fixture)
}

func TestBootstrapCleanRestoreAuthorityRejectsMismatchedPublishedKey(t *testing.T) {
	fixture := newCleanRestoreAuthorityFixture(t, false)
	if err := bootstrapCleanRestoreAuthorityWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, fixture.config); err != nil {
		t.Fatalf("bootstrap error = %v", err)
	}
	active := fixture.plan.Authority.Installation.ActiveKeyFile
	if err := os.WriteFile(active, bytes.Repeat([]byte{0x55}, keyMaterialBytes), keyMaterialFileMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(active, fixture.service.UID, fixture.service.GID); err != nil {
		t.Fatal(err)
	}
	if err := bootstrapCleanRestoreAuthorityWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, fixture.config); !errors.Is(err, ErrConflict) {
		t.Fatalf("mismatched active key error = %v, want conflict", err)
	}
}

func TestBootstrapCleanRestoreAuthorityFailsClosedOnCrashLeftKeyTemporary(t *testing.T) {
	fixture := newCleanRestoreAuthorityFixture(t, false)
	if err := bootstrapCleanRestoreAuthorityWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, fixture.config); err != nil {
		t.Fatalf("bootstrap error = %v", err)
	}
	temporary := filepath.Join(filepath.Dir(fixture.plan.Authority.Installation.ActiveKeyFile), ".carlina-authority-crash")
	if err := os.WriteFile(temporary, bytes.Repeat([]byte{0x66}, keyMaterialBytes), keyMaterialFileMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(temporary, fixture.service.UID, fixture.service.GID); err != nil {
		t.Fatal(err)
	}
	if err := bootstrapCleanRestoreAuthorityWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, fixture.config); !errors.Is(err, ErrConflict) {
		t.Fatalf("crash-left key temporary error = %v, want conflict", err)
	}
	if _, err := os.Lstat(temporary); err != nil {
		t.Fatalf("crash-left temporary was silently removed instead of failing closed: %v", err)
	}
}

func TestBootstrapCleanRestoreAuthorityUsesOneLockAndFailsClosedBeforeMutation(t *testing.T) {
	t.Run("one lock", func(t *testing.T) {
		fixture := newCleanRestoreAuthorityFixture(t, false)
		calls := 0
		acquire := fixture.config.admission.publisher.acquireLock
		fixture.config.admission.publisher.acquireLock = func(ctx context.Context) (*os.File, error) {
			calls++
			return acquire(ctx)
		}
		if err := bootstrapCleanRestoreAuthorityWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, fixture.config); err != nil || calls != 1 {
			t.Fatalf("bootstrap error/calls = %v/%d, want nil/1", err, calls)
		}
	})

	for _, test := range []struct {
		name   string
		adjust func(*cleanRestoreAuthorityConfig) context.Context
	}{
		{
			name: "cancelled", adjust: func(_ *cleanRestoreAuthorityConfig) context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			},
		},
		{
			name: "non root", adjust: func(config *cleanRestoreAuthorityConfig) context.Context {
				config.admission.publisher.requireRoot = true
				config.admission.publisher.isRoot = func() bool { return false }
				config.identity.requireRoot = true
				config.identity.isRoot = func() bool { return false }
				config.key.requireRoot = true
				config.key.isRoot = func() bool { return false }
				return context.Background()
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newCleanRestoreAuthorityFixture(t, false)
			ctx := test.adjust(&fixture.config)
			if err := bootstrapCleanRestoreAuthorityWithConfig(ctx, fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, fixture.config); err == nil {
				t.Fatal("closed gate unexpectedly succeeded")
			}
			assertNoCleanRestoreAuthorityTargets(t, fixture)
		})
	}
}

func newCleanRestoreAuthorityFixture(t *testing.T, includePrevious bool) cleanRestoreAuthorityFixture {
	t.Helper()
	admission := newCleanRestoreAdmissionFixtureWithKeyring(t, includePrevious)
	document := admission.plan.Authority.Installation
	for _, path := range []string{
		admission.publisher.installation, document.LocalRootManifestFile, document.ReleaseStateFile,
		document.ActiveKeyFile, document.PreviousKeyManifestFile,
	} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
	entries, valid := orderedCleanRestoreKeyEntries(admission.manifest)
	if !valid {
		t.Fatal("fixture credential-key entries invalid")
	}
	for _, entry := range entries {
		if err := os.Remove(entry.RestorePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
	for _, directory := range []string{document.RecoveryDirectory, document.DataRoot} {
		if err := os.RemoveAll(directory); err != nil {
			t.Fatal(err)
		}
	}

	serviceUID, serviceGID := convergerTestIDs()
	service := userObservation{Exists: true, UID: serviceUID, GID: serviceGID, Home: "/nonexistent", Shell: "/usr/sbin/nologin"}
	observer := &fakeIdentityObserver{}
	setExactIdentity(observer, service)
	temporary := 0
	authority := applyConfig{
		installationPath: admission.publisher.installation, lockPath: admission.publisher.lockPath, anchor: admission.publisher.anchor,
		owner: admission.publisher.root, syncFile: unix.Fsync, syncDirectory: unix.Fsync, renameNoReplace: renameNoReplace, now: time.Now,
	}
	config := cleanRestoreAuthorityConfig{
		admission: cleanRestoreAdmissionConfig{publisher: admission.publisher, decodeCipher: identity.NewCredentialCipherFromEncoded},
		authority: authority,
		identity: convergeConfig{isRoot: func() bool { return true }, anchor: admission.publisher.anchor, root: admission.publisher.root,
			identity: observer, syncDir: unix.Fsync},
		key: keyMaterialConfig{isRoot: func() bool { return true }, anchor: admission.publisher.anchor, root: admission.publisher.root,
			write: writeAll, syncFile: unix.Fsync, syncDir: unix.Fsync, renameNoReplace: renameNoReplace,
			temporaryName: func() (string, error) {
				temporary++
				return ".clean-restore-key-" + strconv.Itoa(temporary), nil
			}},
	}
	return cleanRestoreAuthorityFixture{cleanRestoreAdmissionFixture: admission, config: config, service: service}
}

func assertCleanRestoreAuthorityFixture(t *testing.T, fixture cleanRestoreAuthorityFixture) {
	t.Helper()
	document := fixture.plan.Authority.Installation
	assertCleanRestoreExactFile(t, fixture.config.authority.installationPath, mustMarshalInstallationForCleanRestoreTest(t, document), ownerForCleanRestoreFixture(fixture))
	assertCleanRestoreExactFile(t, document.LocalRootManifestFile, mustMarshalLocalRootsForCleanRestoreTest(t, fixture.plan.Authority.LocalRootManifest), ownerForCleanRestoreFixture(fixture))
	markerBytes, err := marshalCleanRestoreAuthorityMarker(fixture.manifest)
	if err != nil {
		t.Fatal(err)
	}
	assertCleanRestoreExactFile(t, cleanRestoreAuthorityMarkerPath(t, fixture), markerBytes, ownerForCleanRestoreFixture(fixture))

	entries, valid := orderedCleanRestoreKeyEntries(fixture.manifest)
	if !valid {
		t.Fatal("fixture credential-key entries invalid")
	}
	for _, entry := range entries {
		expected, err := os.ReadFile(filepath.Join(fixture.bundlePath, filepath.FromSlash(entry.Path)))
		if err != nil {
			t.Fatal(err)
		}
		assertCleanRestoreExactFile(t, entry.RestorePath, expected, owner{uid: fixture.service.UID, gid: fixture.service.GID})
	}
	expectedManifest, err := os.ReadFile(filepath.Join(fixture.bundlePath, filepath.FromSlash(cleanRestoreTestBackupEntry(t, fixture.manifest, BackupFileKeyManifest).Path)))
	if err != nil {
		t.Fatal(err)
	}
	assertCleanRestoreExactFile(t, document.PreviousKeyManifestFile, expectedManifest, owner{uid: fixture.service.UID, gid: fixture.service.GID})
	if keyring, err := identity.LoadCredentialKeyring(document.ActiveKeyFile, document.ActiveKeyID, document.PreviousKeyManifestFile); err != nil ||
		keyring.ActiveKeyID() != fixture.manifest.ActiveKeyID || !equalBackupStrings(keyring.PreviousKeyIDs(), fixture.manifest.PreviousKeyIDs) {
		t.Fatalf("persisted keyring error/key IDs = %v/%#v", err, keyring)
	}
	assertDataDirectories(t, fixture.plan, fixture.config.identity.root, fixture.service)
	if _, err := os.Lstat(document.ReleaseStateFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("authority bootstrap persisted release state: %v", err)
	}
}

func cleanRestoreAuthorityMarkerPath(t *testing.T, fixture cleanRestoreAuthorityFixture) string {
	t.Helper()
	return filepath.Join(fixture.plan.Authority.Installation.RecoveryDirectory, cleanRestoreAuthorityMarkerName)
}

func assertNoCleanRestoreAuthorityTargets(t *testing.T, fixture cleanRestoreAuthorityFixture) {
	t.Helper()
	for _, path := range []string{cleanRestoreAuthorityMarkerPath(t, fixture), fixture.config.authority.installationPath,
		fixture.plan.Authority.Installation.LocalRootManifestFile, fixture.plan.Authority.Installation.ActiveKeyFile,
		fixture.plan.Authority.Installation.PreviousKeyManifestFile} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("closed gate mutated %q: %v", path, err)
		}
	}
}

func assertCleanRestoreExactFile(t *testing.T, path string, want []byte, expected owner) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("exact file %q contents/error = %q/%v", path, got, err)
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != authorityFileMode {
		t.Fatalf("exact file %q mode/error = %#v/%v", path, info, err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != expected.uid || int(stat.Gid) != expected.gid {
		t.Fatalf("exact file %q owner = %#v", path, info.Sys())
	}
}

func ownerForCleanRestoreFixture(fixture cleanRestoreAuthorityFixture) owner {
	return fixture.config.authority.owner
}

func mustMarshalInstallationForCleanRestoreTest(t *testing.T, document setup.InstallationDocument) []byte {
	t.Helper()
	encoded, err := setup.MarshalInstallationDocument(document)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func mustMarshalLocalRootsForCleanRestoreTest(t *testing.T, document setup.LocalRootManifestDocument) []byte {
	t.Helper()
	encoded, err := setup.MarshalLocalRootManifestDocument(document)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}
