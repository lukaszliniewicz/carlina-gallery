//go:build linux

package source

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

func TestLoadLocalRootsFromSetupDocumentUsesCanonicalAuthority(t *testing.T) {
	root := t.TempDir()
	managed := filepath.Join(t.TempDir(), "managed")
	if err := os.Mkdir(managed, 0o700); err != nil {
		t.Fatal(err)
	}
	document := sealedSetupLocalRoots(t, 1, []setup.LocalRootEntry{{ID: "photos", Label: "Photos", HostPath: root}})
	roots, err := LoadLocalRootsFromSetupDocumentWithOptions(document, LocalRootOptions{MaximumFileBytes: 1024}, managed)
	if err != nil {
		t.Fatalf("LoadLocalRootsFromSetupDocumentWithOptions() error = %v", err)
	}
	defer roots.Close() //nolint:errcheck
	configured := roots.ConfiguredRoots()
	if len(configured) != 1 || configured[0].ID != "photos" || configured[0].Label != "Photos" || configured[0].Fingerprint == "" {
		t.Fatalf("ConfiguredRoots() = %#v", configured)
	}
}

func TestLoadLocalRootsFromSetupDocumentRejectsStaleAuthorityWithoutLegacyFallback(t *testing.T) {
	root := t.TempDir()
	canonical := sealedSetupLocalRoots(t, 1, []setup.LocalRootEntry{{ID: "photos", Label: "Photos", HostPath: root}})
	canonical.Digest = strings.Repeat("0", 64)
	if roots, err := LoadLocalRootsFromSetupDocument(canonical); err == nil || roots != nil {
		t.Fatalf("LoadLocalRootsFromSetupDocument(stale) = %#v, %v; want authority rejection", roots, err)
	}

	// The development loader remains explicit and independently supported. A
	// rejected canonical authority must not be reinterpreted as this legacy
	// shape merely because it describes the same operator-selected directory.
	legacyRoots, err := localRootsWithManifest(t, []LocalRootManifestEntry{{ID: "photos", Label: "Photos", HostPath: root}})
	if err != nil {
		t.Fatalf("LoadLocalRoots(legacy development manifest) error = %v", err)
	}
	if err := legacyRoots.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestLoadLocalRootsFromSetupDocumentRejectsSymlinkSpecialAndManagedOverlap(t *testing.T) {
	t.Run("symlink root", func(t *testing.T) {
		parent := t.TempDir()
		target := filepath.Join(parent, "target")
		link := filepath.Join(parent, "link")
		if err := os.Mkdir(target, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		_, err := LoadLocalRootsFromSetupDocument(sealedSetupLocalRoots(t, 1, []setup.LocalRootEntry{{ID: "photos", Label: "Photos", HostPath: link}}))
		if !errors.Is(err, ErrLocalUnsafe) {
			t.Fatalf("LoadLocalRootsFromSetupDocument(symlink) error = %v, want ErrLocalUnsafe", err)
		}
	})
	t.Run("symlink ancestor", func(t *testing.T) {
		parent := t.TempDir()
		root := filepath.Join(parent, "photos")
		if err := os.Mkdir(root, 0o700); err != nil {
			t.Fatal(err)
		}
		aliasParent := filepath.Join(t.TempDir(), "alias")
		if err := os.Symlink(parent, aliasParent); err != nil {
			t.Fatal(err)
		}
		_, err := LoadLocalRootsFromSetupDocument(sealedSetupLocalRoots(t, 1, []setup.LocalRootEntry{{ID: "photos", Label: "Photos", HostPath: filepath.Join(aliasParent, "photos")}}))
		if !errors.Is(err, ErrLocalUnsafe) {
			t.Fatalf("LoadLocalRootsFromSetupDocument(symlink ancestor) error = %v, want ErrLocalUnsafe", err)
		}
	})
	t.Run("special root", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "pipe")
		if err := unix.Mkfifo(path, 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadLocalRootsFromSetupDocument(sealedSetupLocalRoots(t, 1, []setup.LocalRootEntry{{ID: "photos", Label: "Photos", HostPath: path}}))
		if !errors.Is(err, ErrLocalUnsafe) {
			t.Fatalf("LoadLocalRootsFromSetupDocument(special) error = %v, want ErrLocalUnsafe", err)
		}
	})
	t.Run("managed overlap", func(t *testing.T) {
		root := t.TempDir()
		_, err := LoadLocalRootsFromSetupDocument(sealedSetupLocalRoots(t, 1, []setup.LocalRootEntry{{ID: "photos", Label: "Photos", HostPath: root}}), root)
		if !errors.Is(err, ErrLocalUnsafe) {
			t.Fatalf("LoadLocalRootsFromSetupDocument(overlap) error = %v, want ErrLocalUnsafe", err)
		}
	})
}

func TestLoadLocalRootsFromSetupDocumentRejectsPrivilegedManagedBindAlias(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("bind mount test requires CAP_SYS_ADMIN")
	}
	parent := t.TempDir()
	managed := filepath.Join(parent, "managed")
	root := filepath.Join(parent, "source")
	alias := filepath.Join(root, "managed-alias")
	for _, path := range []string{managed, alias} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := unix.Mount(managed, alias, "", unix.MS_BIND, ""); err != nil {
		if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) {
			t.Skip("bind mount capability is unavailable")
		}
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unix.Unmount(alias, 0); err != nil {
			t.Errorf("unmount isolated bind alias: %v", err)
		}
	})
	_, err := LoadLocalRootsFromSetupDocument(sealedSetupLocalRoots(t, 1, []setup.LocalRootEntry{{ID: "photos", Label: "Photos", HostPath: root}}), managed)
	if !errors.Is(err, ErrLocalUnsafe) {
		t.Fatalf("LoadLocalRootsFromSetupDocument(bind alias) error = %v, want ErrLocalUnsafe", err)
	}
}

func TestLoadLocalRootEntriesClosesOpenedDescriptorsOnFailure(t *testing.T) {
	parent := t.TempDir()
	firstPath := filepath.Join(parent, "first")
	secondPath := filepath.Join(parent, "second")
	for _, path := range []string{firstPath, secondPath} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	firstHandle := &trackingLocalRootHandle{}
	_, err := loadLocalRootEntries([]LocalRootManifestEntry{
		{ID: "first", Label: "First", HostPath: firstPath},
		{ID: "second", Label: "Second", HostPath: secondPath},
	}, LocalRootOptions{MaximumFileBytes: 1024, MaximumDiscoveryBytes: 1024}, nil, func(path string) (localRootHandle, string, error) {
		switch path {
		case firstPath:
			return firstHandle, "first", nil
		case secondPath:
			return nil, "", ErrLocalUnsafe
		default:
			t.Fatalf("unexpected canonical path %q", path)
			return nil, "", ErrLocalUnsafe
		}
	})
	if !errors.Is(err, ErrLocalUnsafe) {
		t.Fatalf("loadLocalRootEntries() error = %v, want ErrLocalUnsafe", err)
	}
	if firstHandle.closed != 1 {
		t.Fatalf("first descriptor close count = %d, want 1", firstHandle.closed)
	}
}

func TestLoadLocalRootEntriesRejectsAncestorReplacementBeforeDescriptorOpen(t *testing.T) {
	base := t.TempDir()
	approvedParent := filepath.Join(base, "approved-parent")
	approvedRoot := filepath.Join(approvedParent, "photos")
	replacementParent := filepath.Join(base, "replacement-parent")
	replacementRoot := filepath.Join(replacementParent, "photos")
	for _, path := range []string{approvedRoot, replacementRoot} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	oldParent := approvedParent + "-old"
	_, err := loadLocalRootEntries([]LocalRootManifestEntry{{
		ID: "photos", Label: "Photos", HostPath: approvedRoot,
	}}, LocalRootOptions{MaximumFileBytes: 1024, MaximumDiscoveryBytes: 1024}, nil,
		func(path string) (localRootHandle, string, error) {
			// This seam runs after canonicalLocalDirectory completed its
			// component walk. Replace an ancestor, not the leaf, to prove the
			// actual descriptor open is the no-symlink authority fence.
			if err := os.Rename(approvedParent, oldParent); err != nil {
				return nil, "", err
			}
			if err := os.Symlink(replacementParent, approvedParent); err != nil {
				return nil, "", err
			}
			return openLocalRoot(path)
		})
	if !errors.Is(err, ErrLocalUnsafe) {
		t.Fatalf("loadLocalRootEntries(ancestor replacement) error = %v, want ErrLocalUnsafe", err)
	}
}

type trackingLocalRootHandle struct{ closed int }

func (handle *trackingLocalRootHandle) close() error {
	handle.closed++
	return nil
}
func (*trackingLocalRootHandle) list(string, int) ([]LocalEntry, error)            { return nil, nil }
func (*trackingLocalRootHandle) listDirectories(string, int) ([]LocalEntry, error) { return nil, nil }
func (*trackingLocalRootHandle) validateDirectory(string) (localDirectoryIdentity, error) {
	return "tracking-directory", nil
}
func (handle *trackingLocalRootHandle) openDirectory(string) (localRootHandle, localDirectoryIdentity, error) {
	return handle, "tracking-directory", nil
}
func (*trackingLocalRootHandle) open(string, LocalFilePin) (io.ReadCloser, LocalEntry, error) {
	return nil, LocalEntry{}, ErrNotFound
}

func sealedSetupLocalRoots(t *testing.T, generation uint64, roots []setup.LocalRootEntry) setup.LocalRootManifestDocument {
	t.Helper()
	document, err := setup.SealLocalRootManifestDocument(setup.LocalRootManifestDocument{
		Version: setup.LocalRootManifestDocumentVersion, Generation: generation, Roots: roots,
	})
	if err != nil {
		t.Fatalf("SealLocalRootManifestDocument() error = %v", err)
	}
	return document
}
