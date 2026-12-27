//go:build linux

package setupcheck

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestLinuxProbePathNoFollowAndSpecialFiles(t *testing.T) {
	probe := NewLinuxProbe()
	root := t.TempDir()
	rootObservation, err := probe.Path(root)
	if err != nil || !rootObservation.Exists || rootObservation.Kind != NodeDirectory || !rootObservation.BackingKnown {
		t.Fatalf("root Path() = %#v, %v", rootObservation, err)
	}
	regular := filepath.Join(root, "regular")
	if err := os.WriteFile(regular, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	observation, err := probe.Path(regular)
	if err != nil || !observation.Exists || observation.Kind != NodeFile || observation.Mode != 0o600 || !observation.MountIDKnown || observation.Inode == 0 || observation.BackingKnown {
		t.Fatalf("regular Path() = %#v, %v", observation, err)
	}
	if observation.AvailableBytes == 0 {
		t.Fatal("regular Path() did not report available bytes")
	}
	if err := os.Symlink(regular, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	observation, err = probe.Path(filepath.Join(root, "link"))
	if err != nil || observation.Kind != NodeSymlink {
		t.Fatalf("symlink Path() = %#v, %v", observation, err)
	}
	if err := os.Symlink(root, filepath.Join(root, "current")); err != nil {
		t.Fatal(err)
	}
	observation, err = probe.Path(filepath.Join(root, "current", "regular"))
	if err != nil || observation.Kind != NodeSymlink {
		t.Fatalf("current symlink Path() = %#v, %v", observation, err)
	}
	pipe := filepath.Join(root, "pipe")
	if err := unix.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	observation, err = probe.Path(pipe)
	if err != nil || observation.Kind != NodeSpecial {
		t.Fatalf("fifo Path() = %#v, %v", observation, err)
	}
	observation, err = probe.Path(filepath.Join(root, "missing"))
	if err != nil || observation.Exists {
		t.Fatalf("missing Path() = %#v, %v", observation, err)
	}
}

func TestLinuxProbeReleaseLinkDoesNotFollowTarget(t *testing.T) {
	probe := NewLinuxProbe()
	root := t.TempDir()
	if err := os.Symlink("releases/expected", filepath.Join(root, "current")); err != nil {
		t.Fatal(err)
	}
	observation, err := probe.ReleaseLink(filepath.Join(root, "current"))
	if err != nil || !observation.Exists || !observation.IsSymlink || observation.Target != "releases/expected" || observation.UID != os.Geteuid() || observation.GID != os.Getegid() || observation.Inode == 0 {
		t.Fatalf("ReleaseLink() = %#v, %v", observation, err)
	}
	if err := os.WriteFile(filepath.Join(root, "regular"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	observation, err = probe.ReleaseLink(filepath.Join(root, "regular"))
	if err != nil || !observation.Exists || observation.IsSymlink {
		t.Fatalf("regular ReleaseLink() = %#v, %v", observation, err)
	}
	observation, err = probe.ReleaseLink(filepath.Join(root, "missing"))
	if err != nil || observation.Exists {
		t.Fatalf("missing ReleaseLink() = %#v, %v", observation, err)
	}
}

func TestLinuxProbePathReportsBindMountIDWhenPermitted(t *testing.T) {
	probe := NewLinuxProbe()
	root := t.TempDir()
	dataRoot := filepath.Join(root, "data")
	child := filepath.Join(dataRoot, "managed-originals")
	source := filepath.Join(root, "source")
	for _, directory := range []string{child, source} {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := unix.Mount(source, child, "", unix.MS_BIND, ""); err != nil {
		if err == unix.EPERM || err == unix.EACCES {
			t.Skip("bind mounts require unavailable privilege")
		}
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unix.Unmount(child, 0); err != nil {
			t.Errorf("Unmount() error = %v", err)
		}
	})
	dataObservation, err := probe.Path(dataRoot)
	if err != nil || !dataObservation.MountIDKnown {
		t.Fatalf("data root Path() = %#v, %v", dataObservation, err)
	}
	childObservation, err := probe.Path(child)
	if err != nil || !childObservation.MountIDKnown {
		t.Fatalf("bound child Path() = %#v, %v", childObservation, err)
	}
	if dataObservation.MountID == childObservation.MountID {
		t.Fatal("bind mount did not produce a distinct mount ID")
	}
}

func TestLinuxProbePathPhysicalIdentityDetectsBindAliasWhenPermitted(t *testing.T) {
	probe := NewLinuxProbe()
	root := t.TempDir()
	first := filepath.Join(root, "first")
	second := filepath.Join(root, "second")
	for _, directory := range []string{first, second} {
		if err := os.Mkdir(directory, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := unix.Mount(first, second, "", unix.MS_BIND, ""); err != nil {
		if err == unix.EPERM || err == unix.EACCES {
			t.Skip("bind mounts require unavailable privilege")
		}
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unix.Unmount(second, 0); err != nil {
			t.Errorf("Unmount() error = %v", err)
		}
	})
	firstObservation, err := probe.Path(first)
	if err != nil || !firstObservation.DeviceKnown || firstObservation.Device == 0 || firstObservation.Inode == 0 {
		t.Fatalf("first Path() = %#v, %v", firstObservation, err)
	}
	secondObservation, err := probe.Path(second)
	if err != nil || !secondObservation.DeviceKnown || secondObservation.Device == 0 || secondObservation.Inode == 0 {
		t.Fatalf("second Path() = %#v, %v", secondObservation, err)
	}
	if firstObservation.Device != secondObservation.Device || firstObservation.Inode != secondObservation.Inode {
		t.Fatalf("bind identities differ: %#v %#v", firstObservation, secondObservation)
	}
	expectations := []pathExpectation{
		{code: CheckReleaseRoot, path: first, kind: NodeDirectory},
		{code: CheckMediaStackRoot, path: second, kind: NodeDirectory},
	}
	aliases, unavailable := protectedDirectoryAliases(expectations, map[CheckCode]PathObservation{
		CheckReleaseRoot:    firstObservation,
		CheckMediaStackRoot: secondObservation,
	}, map[CheckCode]bool{CheckReleaseRoot: true, CheckMediaStackRoot: true})
	if !aliases[CheckReleaseRoot] || !aliases[CheckMediaStackRoot] || len(unavailable) != 0 {
		t.Fatalf("bind alias = %#v unavailable = %#v", aliases, unavailable)
	}
}

func TestLinuxProbePathBackingSubtreeDetectsUnobservedBindWhenPermitted(t *testing.T) {
	probe := NewLinuxProbe()
	root := t.TempDir()
	releaseRoot := filepath.Join(root, "release-root")
	unobservedChild := filepath.Join(releaseRoot, "unobserved-child")
	mediaRoot := filepath.Join(root, "media-root")
	for _, directory := range []string{unobservedChild, mediaRoot} {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := unix.Mount(unobservedChild, mediaRoot, "", unix.MS_BIND, ""); err != nil {
		if err == unix.EPERM || err == unix.EACCES {
			t.Skip("bind mounts require unavailable privilege")
		}
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unix.Unmount(mediaRoot, 0); err != nil {
			t.Errorf("Unmount() error = %v", err)
		}
	})
	releaseObservation, err := probe.Path(releaseRoot)
	if err != nil {
		t.Fatalf("release Path() = %#v, %v", releaseObservation, err)
	}
	mediaObservation, err := probe.Path(mediaRoot)
	if err != nil {
		t.Fatalf("media Path() = %#v, %v", mediaObservation, err)
	}
	expectations := []pathExpectation{
		{code: CheckReleaseRoot, path: releaseRoot, kind: NodeDirectory},
		{code: CheckMediaStackRoot, path: mediaRoot, kind: NodeDirectory},
	}
	aliases, unavailable := protectedDirectoryAliases(expectations, map[CheckCode]PathObservation{
		CheckReleaseRoot:    releaseObservation,
		CheckMediaStackRoot: mediaObservation,
	}, map[CheckCode]bool{CheckReleaseRoot: true, CheckMediaStackRoot: true})
	if aliases[CheckReleaseRoot] && aliases[CheckMediaStackRoot] && len(unavailable) == 0 {
		return
	}
	if unavailable[CheckReleaseRoot] && unavailable[CheckMediaStackRoot] {
		// Filesystems whose descriptor device identity cannot be reconciled
		// with mountinfo still reject the configured bind safely.
		return
	}
	if !aliases[CheckReleaseRoot] || !aliases[CheckMediaStackRoot] || len(unavailable) != 0 {
		t.Fatalf("backing subtree alias = %#v unavailable = %#v", aliases, unavailable)
	}
}

func TestSetupCheckMountInfoBindsPathToDescriptor(t *testing.T) {
	entries, ok := parseSetupCheckMountInfo([]byte("42 1 0:35 /backing/release /declared/release rw - btrfs /dev/sda4 rw\n"))
	if !ok {
		t.Fatal("valid mountinfo did not parse")
	}
	descriptorDevice := unix.Mkdev(0, 55)
	mountBackingDevice := unix.Mkdev(0, 35)
	observation := PathObservation{Exists: true, MountID: 42, MountIDKnown: true, Device: descriptorDevice, DeviceKnown: true}
	returnedBackingDevice, backingPath, ok := setupCheckBackingForObservation(entries, "/declared/release/private-child", observation)
	if !ok || returnedBackingDevice != mountBackingDevice || backingPath != "/backing/release/private-child" {
		t.Fatalf("backing = %d %q %v", returnedBackingDevice, backingPath, ok)
	}
	if descriptorDevice == mountBackingDevice {
		t.Fatal("Btrfs-style descriptor and mount backing devices did not differ")
	}
	if _, _, ok := setupCheckBackingForObservation(entries, "/declared/release", PathObservation{Exists: true, MountID: 43, MountIDKnown: true}); ok {
		t.Fatal("accepted mismatched descriptor mount ID")
	}
	if _, ok := parseSetupCheckMountInfo([]byte("malformed\n")); ok {
		t.Fatal("malformed mountinfo parsed")
	}
	ambiguous, ok := parseSetupCheckMountInfo([]byte("42 1 8:2 /a /declared rw - ext4 /dev/a rw\n43 1 8:2 /b /declared rw - ext4 /dev/b rw\n"))
	if !ok {
		t.Fatal("ambiguous mountinfo fixture did not parse")
	}
	if _, ok := setupCheckMountEntryForPath(ambiguous, "/declared/child"); ok {
		t.Fatal("ambiguous mountpoint selected")
	}
}

func TestParseOSReleaseRejectsDuplicateKeys(t *testing.T) {
	values, ok := parseOSRelease([]byte("ID=ubuntu\nVERSION_ID=24.04\n"))
	if !ok || values["ID"] != "ubuntu" {
		t.Fatalf("parseOSRelease() = %#v, %v", values, ok)
	}
	if _, ok := parseOSRelease([]byte("ID=\nID=ubuntu\nVERSION_ID=24.04\n")); ok {
		t.Fatal("parseOSRelease() accepted duplicate key")
	}
}

func TestLinuxPlatformRequiresAffirmativePID1CgroupEvidence(t *testing.T) {
	tests := []struct {
		name      string
		kernel    string
		evidence  containerEvidence
		want      Platform
		wantError bool
	}{
		{name: "marker", kernel: "6.8.0", evidence: containerEvidence{markerPresent: true}, want: PlatformContainer},
		{name: "docker cgroup", kernel: "6.8.0", evidence: containerEvidence{cgroup: []byte("0::/docker/abc\n")}, want: PlatformContainer},
		{name: "lxc cgroup", kernel: "6.8.0", evidence: containerEvidence{cgroup: []byte("0::/lxc/guest\n")}, want: PlatformContainer},
		{name: "nspawn machine slice", kernel: "6.8.0", evidence: containerEvidence{cgroup: []byte("0::/machine.slice/machine-guest.scope\n")}, want: PlatformContainer},
		{name: "nspawn service", kernel: "6.8.0", evidence: containerEvidence{cgroup: []byte("0::/system.slice/systemd-nspawn@guest.service\n")}, want: PlatformContainer},
		{name: "wsl two after native evidence", kernel: "6.6.87.2-microsoft-standard-WSL2", evidence: containerEvidence{cgroup: []byte("0::/init.scope\n")}, want: PlatformWSL2},
		{name: "wsl one after native evidence", kernel: "4.19-microsoft", evidence: containerEvidence{cgroup: []byte("0::/init.scope\n")}, want: PlatformWSL1},
		{name: "native init scope", kernel: "6.8.0-generic", evidence: containerEvidence{cgroup: []byte("0::/init.scope\n")}, want: PlatformNative},
		{name: "exact root namespace", kernel: "6.8.0-generic", evidence: containerEvidence{cgroup: []byte("0::/\n")}, want: PlatformUnknown, wantError: true},
		{name: "malformed", kernel: "6.8.0-generic", evidence: containerEvidence{cgroup: []byte("malformed\n")}, want: PlatformUnknown, wantError: true},
		{name: "multiple layouts", kernel: "6.8.0-generic", evidence: containerEvidence{cgroup: []byte("0::/init.scope\n0::/docker/abc\n")}, want: PlatformUnknown, wantError: true},
		{name: "unknown layout", kernel: "6.8.0-generic", evidence: containerEvidence{cgroup: []byte("0::/user.slice/user-1000.slice\n")}, want: PlatformUnknown, wantError: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := linuxPlatform(test.kernel, test.evidence)
			if got != test.want || (err != nil) != test.wantError {
				t.Fatalf("linuxPlatform() = %q, %v; want %q, error=%v", got, err, test.want, test.wantError)
			}
		})
	}
}

func TestObserveContainerEvidenceRequiresCgroupWithoutMarker(t *testing.T) {
	_, err := observeContainerEvidence(func(name string) ([]byte, bool, error) {
		switch name {
		case "/run/systemd/container", "/.dockerenv", "/run/.containerenv", "/proc/1/cgroup":
			return nil, false, nil
		default:
			t.Fatalf("unexpected probe path %q", name)
			return nil, false, nil
		}
	})
	if err == nil {
		t.Fatal("observeContainerEvidence() accepted missing cgroup evidence")
	}

	evidence, err := observeContainerEvidence(func(name string) ([]byte, bool, error) {
		if name == "/.dockerenv" {
			return []byte("present"), true, nil
		}
		return nil, false, nil
	})
	if err != nil || !evidence.markerPresent {
		t.Fatalf("marker evidence = %#v, %v", evidence, err)
	}
}

func TestSafeAncestorStatRejectsSharedOrNonRootDirectory(t *testing.T) {
	for _, test := range []struct {
		name string
		stat unix.Stat_t
	}{
		{name: "root owned private", stat: unix.Stat_t{Mode: unix.S_IFDIR | 0o755, Uid: 0}},
		{name: "world writable", stat: unix.Stat_t{Mode: unix.S_IFDIR | 0o777, Uid: 0}},
		{name: "group writable", stat: unix.Stat_t{Mode: unix.S_IFDIR | 0o775, Uid: 0}},
		{name: "non root", stat: unix.Stat_t{Mode: unix.S_IFDIR | 0o755, Uid: 1000}},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := safeAncestorStat(test.stat)
			want := test.name == "root owned private"
			if got != want {
				t.Fatalf("safeAncestorStat(%#v) = %v, want %v", test.stat, got, want)
			}
		})
	}
}

func TestLinuxProbePathReportsUnsafeSharedAndNonRootParents(t *testing.T) {
	probe := NewLinuxProbe()
	root := t.TempDir()
	for _, test := range []struct {
		name    string
		prepare func(string) error
	}{
		{name: "world writable", prepare: func(parent string) error { return os.Chmod(parent, 0o777) }},
		{name: "non-root", prepare: func(parent string) error {
			if os.Geteuid() == 0 {
				return os.Chown(parent, 1, 1)
			}
			return nil
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			parent := filepath.Join(root, test.name)
			if err := os.Mkdir(parent, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := test.prepare(parent); err != nil {
				t.Fatal(err)
			}
			child := filepath.Join(parent, "declared")
			if err := os.WriteFile(child, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			observation, err := probe.Path(child)
			if err != nil || !observation.Exists || observation.AncestorsSafe {
				t.Fatalf("Path() = %#v, %v", observation, err)
			}
		})
	}
}
