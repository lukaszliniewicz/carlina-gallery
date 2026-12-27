//go:build linux

package source

import (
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
			"100 36 8:1 /srv/carlina/previews/cache /mnt/source-alias rw,relatime - ext4 /dev/sda rw\n"))
	if err != nil {
		t.Fatal(err)
	}
	overlaps, err := linuxMountBackedDirectoriesOverlapFromEntries(entries,
		"/mnt/source-alias/photos", "/srv/carlina/previews/cache")
	if err != nil || !overlaps {
		t.Fatalf("managed bind alias overlap = %t, %v; want true", overlaps, err)
	}
}

func TestLinuxMountInfoRejectsManagedMountInsideSourceRoot(t *testing.T) {
	entries, err := parseLinuxMountInfo([]byte(
		"36 25 8:1 / / rw,relatime - ext4 /dev/sda rw\n" +
			"100 36 8:1 /srv/carlina/previews/cache /source/cache-alias rw,relatime - ext4 /dev/sda rw\n"))
	if err != nil {
		t.Fatal(err)
	}
	overlaps, err := linuxMountBackedDirectoriesOverlapFromEntries(entries, "/source", "/srv/carlina/previews/cache")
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
		"/mnt/source alias/photos", "/srv/carlina/previews")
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
	folder := openTestFolder(t, canonicalSource, "/")
	if overlaps, err := localMountBackedDirectoriesOverlap(canonicalSource, managed, folder); err != nil || !overlaps {
		t.Fatalf("mountinfo managed child alias overlap = %t, %v; want true", overlaps, err)
	}
	_, err = localRootsWithManifest(t, []LocalRootManifestEntry{{ID: "photos", Label: "Photos", HostPath: source}}, managed)
	if err == nil || !strings.Contains(err.Error(), "overlaps a Carlina-managed directory") {
		t.Fatalf("LoadLocalRoots(bind child alias overlap) = %v", err)
	}
}
