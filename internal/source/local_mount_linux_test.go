//go:build linux

package source

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestLinuxMountInfoRejectsManagedBindAlias(t *testing.T) {
	entries, err := parseLinuxMountInfo([]byte(
		"36 25 8:1 / / rw,relatime - ext4 /dev/sda rw\n" +
			"100 36 8:1 /srv/carlina/derivatives/cache /mnt/source-alias rw,relatime - ext4 /dev/sda rw\n"))
	if err != nil {
		t.Fatal(err)
	}
	overlaps, err := linuxMountBackedDirectoriesOverlapFromEntries(entries,
		"/mnt/source-alias/photos", "/srv/carlina/derivatives/cache")
	if err != nil || !overlaps {
		t.Fatalf("managed bind alias overlap = %t, %v; want true", overlaps, err)
	}
}

func TestLinuxMountInfoRejectsManagedMountInsideSourceRoot(t *testing.T) {
	entries, err := parseLinuxMountInfo([]byte(
		"36 25 8:1 / / rw,relatime - ext4 /dev/sda rw\n" +
			"100 36 8:1 /srv/carlina/derivatives/cache /source/cache-alias rw,relatime - ext4 /dev/sda rw\n"))
	if err != nil {
		t.Fatal(err)
	}
	overlaps, err := linuxMountBackedDirectoriesOverlapFromEntries(entries, "/source", "/srv/carlina/derivatives/cache")
	if err != nil || !overlaps {
		t.Fatalf("managed descendant bind overlap = %t, %v; want true", overlaps, err)
	}
}

func TestLinuxMountInfoAllowsDisjointBackingsAndDecodesEscapes(t *testing.T) {
	entries, err := parseLinuxMountInfo([]byte(
		"36 25 8:1 / / rw,relatime - ext4 /dev/sda rw\n" +
			"100 36 8:1 /srv/source /mnt/source\\040alias rw,relatime - ext4 /dev/sda rw\n"))
	if err != nil {
		t.Fatal(err)
	}
	if entries[1].mountpoint != "/mnt/source alias" {
		t.Fatalf("decoded mountpoint = %q", entries[1].mountpoint)
	}
	overlaps, err := linuxMountBackedDirectoriesOverlapFromEntries(entries,
		"/mnt/source alias/photos", "/srv/carlina/derivatives")
	if err != nil || overlaps {
		t.Fatalf("disjoint backing overlap = %t, %v; want false", overlaps, err)
	}
	if _, err := parseLinuxMountInfo([]byte("bad mountinfo\n")); err == nil {
		t.Fatal("parse malformed mountinfo error = nil")
	}
}

func TestLoadLocalRootsRejectsPrivilegedBindAlias(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("bind mount test requires CAP_SYS_ADMIN")
	}
	parent := t.TempDir()
	managed := filepath.Join(parent, "managed")
	source := filepath.Join(parent, "source")
	alias := filepath.Join(source, "cache-alias")
	if err := os.Mkdir(managed, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(source, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(alias, 0o700); err != nil {
		t.Fatal(err)
	}
	// This is the actual bypass shape. The configured source root and managed
	// directory are lexical siblings with distinct directory identities; only a
	// child bind mount exposes managed bytes below the source root.
	if localDirectoriesOverlap(source, managed) {
		t.Fatal("test setup unexpectedly overlaps before the bind mount")
	}
	if err := unix.Mount(managed, alias, "", unix.MS_BIND, ""); err != nil {
		if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) {
			t.Skip("bind mount capability is unavailable")
		}
		t.Fatal(err)
	}
	defer func() {
		if err := unix.Unmount(alias, 0); err != nil {
			t.Errorf("unmount isolated bind alias: %v", err)
		}
	}()
	canonicalSource, err := canonicalLocalDirectory(source)
	if err != nil {
		t.Fatal(err)
	}
	handle, _, err := openLocalRoot(canonicalSource)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.close() //nolint:errcheck
	if overlaps, err := localMountBackedDirectoriesOverlap(canonicalSource, managed, handle); err != nil || !overlaps {
		t.Fatalf("mountinfo managed child alias overlap = %t, %v; want true", overlaps, err)
	}
	document, err := json.Marshal(LocalRootManifest{Roots: []LocalRootManifestEntry{{
		ID: "photos", Label: "Photos", HostPath: source,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(parent, "roots.json")
	if err := os.WriteFile(manifestPath, document, 0o600); err != nil {
		t.Fatal(err)
	}
	if roots, err := LoadLocalRootsWithOptions(manifestPath, LocalRootOptions{MaximumFileBytes: 1024}, managed); err == nil {
		if roots != nil {
			_ = roots.Close()
		}
		t.Fatal("LoadLocalRootsWithOptions(bind child alias overlap) error = nil")
	} else if !strings.Contains(err.Error(), "overlaps a Carlina-managed directory") {
		t.Fatalf("LoadLocalRootsWithOptions(bind child alias overlap) = %v", err)
	}
}
