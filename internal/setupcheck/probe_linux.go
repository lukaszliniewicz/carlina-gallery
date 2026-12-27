//go:build linux

package setupcheck

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/user"
	"runtime"
	"strconv"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

const maxHostTextBytes = 64 << 10

// NewLinuxProbe returns the standard read-only Linux observer. It neither
// invokes host commands nor follows a configured path symlink.
func NewLinuxProbe() Probe { return linuxProbe{} }

type linuxProbe struct{}

func (linuxProbe) Host() (HostObservation, error) {
	osRelease, err := readSmallFile("/etc/os-release")
	if err != nil {
		return HostObservation{}, err
	}
	pid1, err := readSmallFile("/proc/1/comm")
	if err != nil {
		return HostObservation{}, err
	}
	kernelRelease, err := readSmallFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return HostObservation{}, err
	}
	values, ok := parseOSRelease(osRelease)
	if !ok {
		return HostObservation{}, errors.New("invalid os release")
	}
	platform, err := observedLinuxPlatform(string(kernelRelease))
	if err != nil {
		return HostObservation{}, err
	}
	return HostObservation{
		GOOS: runtime.GOOS, GOARCH: runtime.GOARCH,
		Ubuntu2404:  values["ID"] == "ubuntu" && values["VERSION_ID"] == "24.04",
		PID1Systemd: strings.TrimSpace(string(pid1)) == "systemd",
		Platform:    platform,
	}, nil
}

func (linuxProbe) ServiceAccount(name string) (AccountObservation, error) {
	if name != fixedServiceIdentity {
		return AccountObservation{}, errors.New("unexpected service identity")
	}
	entry, err := servicePasswdEntry(name)
	if err != nil {
		var unknown user.UnknownUserError
		if errors.As(err, &unknown) {
			return AccountObservation{Exists: false}, nil
		}
		return AccountObservation{}, err
	}
	uid, err := strconv.Atoi(entry.uid)
	if err != nil {
		return AccountObservation{}, errors.New("invalid service uid")
	}
	gid, err := strconv.Atoi(entry.gid)
	if err != nil {
		return AccountObservation{}, errors.New("invalid service gid")
	}
	return AccountObservation{
		Exists: true, UID: uid, GID: gid,
		NoLoginShell:   entry.shell == "/usr/sbin/nologin" || entry.shell == "/sbin/nologin" || entry.shell == "/bin/false",
		NoOrdinaryHome: entry.home == "" || entry.home == "/nonexistent" || entry.home == "/var/empty",
	}, nil
}

type passwdEntry struct{ uid, gid, home, shell string }

func servicePasswdEntry(name string) (passwdEntry, error) {
	// os/user gives the platform's authoritative lookup behavior. The bounded
	// passwd read is only for shell, which os/user intentionally omits; it never
	// reads shadow data or exposes the password field.
	if _, err := user.Lookup(name); err != nil {
		return passwdEntry{}, err
	}
	contents, err := readSmallFile("/etc/passwd")
	if err != nil {
		return passwdEntry{}, err
	}
	for _, line := range bytes.Split(contents, []byte{'\n'}) {
		fields := strings.Split(string(line), ":")
		if len(fields) == 7 && fields[0] == name {
			return passwdEntry{uid: fields[2], gid: fields[3], home: fields[5], shell: fields[6]}, nil
		}
	}
	return passwdEntry{}, user.UnknownUserError(name)
}

func (linuxProbe) Path(path string) (PathObservation, error) {
	fd, pathState, ancestorsSafe, err := openNoFollow(path)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return PathObservation{Exists: false, AncestorsSafe: ancestorsSafe}, nil
		}
		if errors.Is(err, errUnsafePath) {
			return PathObservation{Exists: true, AncestorsSafe: ancestorsSafe, Kind: pathState}, nil
		}
		return PathObservation{}, err
	}
	defer unix.Close(fd)
	if pathState != NodeUnknown {
		return PathObservation{Exists: true, AncestorsSafe: ancestorsSafe, Kind: pathState}, nil
	}
	observation, err := inspectFD(fd)
	if err != nil {
		return PathObservation{}, err
	}
	observation.AncestorsSafe = ancestorsSafe
	if observation.Kind == NodeDirectory {
		if device, backingPath, known := linuxPathBacking(path, observation); known {
			observation.BackingDevice = device
			observation.BackingPath = backingPath
			observation.BackingKnown = true
		}
	}
	return observation, nil
}

// ReleaseLink reads exactly the configured activation link without following
// either the link or any ancestor. Its target is only an opaque comparison
// value for Inspector; this method never resolves or opens it.
func (linuxProbe) ReleaseLink(path string) (ReleaseLinkObservation, error) {
	parentFD, name, ancestorsSafe, err := openNoFollowParent(path)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return ReleaseLinkObservation{Exists: false}, nil
		}
		if errors.Is(err, errUnsafePath) {
			return ReleaseLinkObservation{AncestorsSafe: false}, nil
		}
		return ReleaseLinkObservation{}, err
	}
	defer unix.Close(parentFD)
	before, err := inspectReleaseLinkIdentity(parentFD, name)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return ReleaseLinkObservation{Exists: false}, nil
		}
		return ReleaseLinkObservation{}, err
	}
	if !before.isSymlink {
		return ReleaseLinkObservation{Exists: true, AncestorsSafe: ancestorsSafe}, nil
	}
	buffer := make([]byte, 4097)
	count, err := unix.Readlinkat(parentFD, name, buffer)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return ReleaseLinkObservation{Exists: false}, nil
		}
		return ReleaseLinkObservation{}, err
	}
	if count == 0 || count == len(buffer) {
		return ReleaseLinkObservation{Exists: true, AncestorsSafe: ancestorsSafe, IsSymlink: true, UID: before.uid, GID: before.gid, Inode: before.inode}, nil
	}
	after, err := inspectReleaseLinkIdentity(parentFD, name)
	if err != nil || !sameReleaseLinkIdentity(before, after) {
		return ReleaseLinkObservation{Exists: true, AncestorsSafe: ancestorsSafe, IsSymlink: true, UID: before.uid, GID: before.gid, Inode: before.inode}, nil
	}
	return ReleaseLinkObservation{Exists: true, AncestorsSafe: ancestorsSafe, IsSymlink: true, UID: before.uid, GID: before.gid, Inode: before.inode, Target: string(buffer[:count])}, nil
}

func (linuxProbe) ReleaseTree(ctx context.Context, root string, manifestBytes, signature []byte, manifest setup.ReleaseManifest) (TreeObservation, error) {
	if ctx == nil || ctx.Err() != nil {
		return TreeObservation{}, errors.New("release-tree context unavailable")
	}
	valid := verifyReleaseTreeContext(ctx, root, manifestBytes, signature, manifest)
	if ctx.Err() != nil {
		return TreeObservation{}, errors.New("release-tree context expired")
	}
	return TreeObservation{Valid: valid}, nil
}

func readSmallFile(name string) ([]byte, error) {
	file, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	contents, err := io.ReadAll(io.LimitReader(file, maxHostTextBytes+1))
	if err != nil {
		return nil, err
	}
	if len(contents) > maxHostTextBytes {
		return nil, errors.New("host text too large")
	}
	return contents, nil
}

func parseOSRelease(contents []byte) (map[string]string, bool) {
	if len(contents) == 0 || len(contents) > maxHostTextBytes || bytes.IndexByte(contents, 0) >= 0 {
		return nil, false
	}
	values := make(map[string]string)
	for _, line := range strings.Split(string(contents), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, found := strings.Cut(line, "=")
		if !found || key == "" || len(key) > 64 || len(value) > 512 {
			return nil, false
		}
		if _, duplicate := values[key]; duplicate {
			return nil, false
		}
		if strings.HasPrefix(value, "\"") && strings.HasSuffix(value, "\"") && len(value) >= 2 {
			value = value[1 : len(value)-1]
		}
		if strings.ContainsAny(value, "\r\x00") {
			return nil, false
		}
		values[key] = value
	}
	return values, values["ID"] != "" && values["VERSION_ID"] != ""
}

func observedLinuxPlatform(kernelRelease string) (Platform, error) {
	evidence, err := observedContainerEvidence()
	if err != nil {
		return PlatformUnknown, err
	}
	return linuxPlatform(kernelRelease, evidence)
}

func observedContainerEvidence() (containerEvidence, error) {
	return observeContainerEvidence(readOptionalSmallFile)
}

func observeContainerEvidence(read func(string) ([]byte, bool, error)) (containerEvidence, error) {
	for _, marker := range []string{"/run/systemd/container", "/.dockerenv", "/run/.containerenv"} {
		_, present, err := read(marker)
		if err != nil {
			return containerEvidence{}, err
		}
		if present {
			return containerEvidence{markerPresent: true}, nil
		}
	}
	cgroup, present, err := read("/proc/1/cgroup")
	if err != nil {
		return containerEvidence{}, err
	}
	if !present {
		return containerEvidence{}, errors.New("missing proc cgroup")
	}
	return containerEvidence{cgroup: cgroup}, nil
}

func readOptionalSmallFile(name string) ([]byte, bool, error) {
	contents, err := readSmallFile(name)
	if err == nil {
		return contents, true, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	return nil, false, err
}

type containerEvidence struct {
	markerPresent bool
	cgroup        []byte
}

func linuxPlatform(kernelRelease string, evidence containerEvidence) (Platform, error) {
	if evidence.markerPresent {
		return PlatformContainer, nil
	}
	switch classifyPID1Cgroup(evidence.cgroup) {
	case PlatformContainer:
		return PlatformContainer, nil
	case PlatformNative:
		value := strings.ToLower(kernelRelease)
		if strings.Contains(value, "microsoft") {
			if strings.Contains(value, "wsl2") {
				return PlatformWSL2, nil
			}
			return PlatformWSL1, nil
		}
		return PlatformNative, nil
	default:
		return PlatformUnknown, errors.New("unrecognized pid1 cgroup")
	}
}

// classifyPID1Cgroup admits just one affirmative host shape: cgroup v2 PID 1
// in /init.scope. Any other non-container shape is deliberately unknown rather
// than inferred native. v1 layouts are not a supported setup profile.
func classifyPID1Cgroup(cgroup []byte) Platform {
	value := strings.TrimSuffix(string(cgroup), "\n")
	if value == "" || strings.ContainsAny(value, "\r\n\x00") {
		return PlatformUnknown
	}
	parts := strings.Split(value, ":")
	if len(parts) != 3 || parts[0] != "0" || parts[1] != "" {
		return PlatformUnknown
	}
	if parts[2] == "/init.scope" {
		return PlatformNative
	}
	if cgroupPathNamesContainer(parts[2]) {
		return PlatformContainer
	}
	return PlatformUnknown
}

func cgroupPathNamesContainer(value string) bool {
	if value == "/" || !strings.HasPrefix(value, "/") || strings.Contains(value, "//") {
		return false
	}
	for _, segment := range strings.Split(strings.TrimPrefix(value, "/"), "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
		switch {
		case segment == "docker", strings.HasPrefix(segment, "docker-"),
			segment == "containerd", strings.HasPrefix(segment, "containerd-"),
			strings.HasPrefix(segment, "kubepods"),
			segment == "libpod", strings.HasPrefix(segment, "libpod-"),
			segment == "podman", strings.HasPrefix(segment, "podman-"),
			segment == "lxc", strings.HasPrefix(segment, "lxc-"), strings.HasPrefix(segment, "lxc."),
			segment == "machine.slice", strings.HasPrefix(segment, "systemd-nspawn"):
			return true
		}
	}
	return false
}

var errUnsafePath = errors.New("unsafe path")

// openNoFollow walks every path component from the root descriptor. It rejects
// a symlink in any component, including a final target, before a regular open
// can block on a FIFO/device. It returns a descriptor for the final object.
func openNoFollow(path string) (int, NodeKind, bool, error) {
	if path == "/" {
		fd, err := unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if err != nil {
			return -1, NodeUnknown, false, err
		}
		ancestorsSafe, err := safeAncestorFD(fd)
		if err != nil {
			_ = unix.Close(fd)
			return -1, NodeUnknown, false, err
		}
		return fd, NodeUnknown, ancestorsSafe, nil
	}
	if path == "" || !strings.HasPrefix(path, "/") || strings.Contains(path, "\x00") {
		return -1, NodeUnknown, false, errUnsafePath
	}
	cleaned := strings.TrimPrefix(path, "/")
	if cleaned == "" || strings.Contains(cleaned, "//") || strings.HasSuffix(cleaned, "/") {
		return -1, NodeUnknown, false, errUnsafePath
	}
	fd, err := unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return -1, NodeUnknown, false, err
	}
	ancestorSafe, err := safeAncestorFD(fd)
	if err != nil {
		_ = unix.Close(fd)
		return -1, NodeUnknown, false, err
	}
	segments := strings.Split(cleaned, "/")
	for index, segment := range segments {
		if segment == "" || segment == "." || segment == ".." {
			_ = unix.Close(fd)
			return -1, NodeUnknown, false, errUnsafePath
		}
		next, openErr := unix.Openat(fd, segment, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		_ = unix.Close(fd)
		if openErr != nil {
			return -1, NodeUnknown, ancestorSafe, openErr
		}
		var stat unix.Stat_t
		if statErr := unix.Fstat(next, &stat); statErr != nil {
			_ = unix.Close(next)
			return -1, NodeUnknown, ancestorSafe, statErr
		}
		if stat.Mode&unix.S_IFMT == unix.S_IFLNK {
			_ = unix.Close(next)
			return -1, NodeSymlink, false, errUnsafePath
		}
		if index < len(segments)-1 && stat.Mode&unix.S_IFMT != unix.S_IFDIR {
			_ = unix.Close(next)
			return -1, NodeSpecial, false, errUnsafePath
		}
		if index < len(segments)-1 && !safeAncestorStat(stat) {
			ancestorSafe = false
		}
		fd = next
	}
	return fd, NodeUnknown, ancestorSafe, nil
}

// openNoFollowParent returns a stable descriptor for a declared link's parent
// and the final lexical component. Readlinkat then reads the link itself
// without resolving it. This deliberately has no generic path-resolution API.
func openNoFollowParent(path string) (int, string, bool, error) {
	if path == "" || !strings.HasPrefix(path, "/") || strings.Contains(path, "\x00") {
		return -1, "", false, errUnsafePath
	}
	cleaned := strings.TrimPrefix(path, "/")
	if cleaned == "" || strings.Contains(cleaned, "//") || strings.HasSuffix(cleaned, "/") {
		return -1, "", false, errUnsafePath
	}
	segments := strings.Split(cleaned, "/")
	for _, segment := range segments {
		if segment == "" || segment == "." || segment == ".." {
			return -1, "", false, errUnsafePath
		}
	}
	fd, err := unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return -1, "", false, err
	}
	ancestorSafe, err := safeAncestorFD(fd)
	if err != nil {
		_ = unix.Close(fd)
		return -1, "", false, err
	}
	for _, segment := range segments[:len(segments)-1] {
		next, openErr := unix.Openat(fd, segment, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		_ = unix.Close(fd)
		if openErr != nil {
			return -1, "", ancestorSafe, openErr
		}
		var stat unix.Stat_t
		if statErr := unix.Fstat(next, &stat); statErr != nil {
			_ = unix.Close(next)
			return -1, "", ancestorSafe, statErr
		}
		if stat.Mode&unix.S_IFMT != unix.S_IFDIR {
			_ = unix.Close(next)
			return -1, "", false, errUnsafePath
		}
		if !safeAncestorStat(stat) {
			ancestorSafe = false
		}
		fd = next
	}
	return fd, segments[len(segments)-1], ancestorSafe, nil
}

func safeAncestorFD(fd int) (bool, error) {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return false, err
	}
	return safeAncestorStat(stat), nil
}

func safeAncestorStat(stat unix.Stat_t) bool {
	return stat.Mode&unix.S_IFMT == unix.S_IFDIR && stat.Uid == 0 && stat.Mode&0o022 == 0
}

type releaseLinkIdentity struct {
	isSymlink bool
	uid       int
	gid       int
	inode     uint64
	mode      uint32
}

func inspectReleaseLinkIdentity(parentFD int, name string) (releaseLinkIdentity, error) {
	var stat unix.Stat_t
	if err := unix.Fstatat(parentFD, name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return releaseLinkIdentity{}, err
	}
	return releaseLinkIdentity{isSymlink: stat.Mode&unix.S_IFMT == unix.S_IFLNK, uid: int(stat.Uid), gid: int(stat.Gid), inode: stat.Ino, mode: uint32(stat.Mode)}, nil
}

func sameReleaseLinkIdentity(first, second releaseLinkIdentity) bool {
	return first.isSymlink && second.isSymlink && first.uid == second.uid && first.gid == second.gid && first.inode != 0 && first.inode == second.inode && first.mode == second.mode
}

func inspectFD(fd int) (PathObservation, error) {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return PathObservation{}, err
	}
	var filesystemStat unix.Statfs_t
	if err := unix.Fstatfs(fd, &filesystemStat); err != nil {
		return PathObservation{}, err
	}
	observation := PathObservation{
		Exists: true, Kind: nodeKind(stat.Mode), UID: int(stat.Uid), GID: int(stat.Gid), Mode: uint32(stat.Mode & 0o7777),
		Filesystem: filesystemFromMagic(uint64(filesystemStat.Type)), Inode: stat.Ino,
	}
	if filesystemStat.Bavail > 0 && filesystemStat.Bsize > 0 {
		available := uint64(filesystemStat.Bavail)
		blockSize := uint64(filesystemStat.Bsize)
		if available <= ^uint64(0)/blockSize {
			observation.AvailableBytes = available * blockSize
		}
	}
	var statx unix.Statx_t
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH|unix.AT_NO_AUTOMOUNT|unix.AT_STATX_FORCE_SYNC, unix.STATX_MNT_ID|unix.STATX_INO, &statx); err == nil &&
		statx.Mask&unix.STATX_INO != 0 && statx.Ino == stat.Ino {
		device := unix.Mkdev(statx.Dev_major, statx.Dev_minor)
		if device != 0 {
			observation.Device, observation.DeviceKnown = device, true
		}
		if statx.Mask&unix.STATX_MNT_ID != 0 && statx.Mnt_id != 0 {
			observation.MountID, observation.MountIDKnown = statx.Mnt_id, true
		}
	}
	return observation, nil
}

func nodeKind(mode uint32) NodeKind {
	switch mode & unix.S_IFMT {
	case unix.S_IFDIR:
		return NodeDirectory
	case unix.S_IFREG:
		return NodeFile
	case unix.S_IFLNK:
		return NodeSymlink
	default:
		return NodeSpecial
	}
}

func filesystemFromMagic(value uint64) Filesystem {
	switch value {
	case unix.EXT4_SUPER_MAGIC:
		return FilesystemExt4
	case unix.XFS_SUPER_MAGIC:
		return FilesystemXFS
	case unix.BTRFS_SUPER_MAGIC:
		return FilesystemBtrfs
	case unix.NFS_SUPER_MAGIC:
		return FilesystemNFS
	case unix.CIFS_SUPER_MAGIC:
		return FilesystemCIFS
	case unix.OVERLAYFS_SUPER_MAGIC:
		return FilesystemOverlay
	case unix.FUSE_SUPER_MAGIC:
		return FilesystemFUSE
	case unix.V9FS_MAGIC:
		return Filesystem9P
	default:
		return FilesystemUnknown
	}
}
