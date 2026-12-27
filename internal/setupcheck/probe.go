package setupcheck

import (
	"context"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

// Platform is the small virtualisation distinction relevant to the supported
// profile. It deliberately does not attempt generic VM/container detection.
type Platform string

const (
	PlatformNative    Platform = "native"
	PlatformWSL2      Platform = "wsl2"
	PlatformWSL1      Platform = "wsl1"
	PlatformContainer Platform = "container"
	PlatformUnknown   Platform = "unknown"
)

// HostObservation contains only values needed to make the supported-profile
// decision. Implementations must keep source reads bounded.
type HostObservation struct {
	GOOS        string
	GOARCH      string
	Ubuntu2404  bool
	PID1Systemd bool
	Platform    Platform
}

// AccountObservation describes the one fixed service account without exposing
// passwd records or shadow data.
type AccountObservation struct {
	Exists         bool
	UID            int
	GID            int
	NoLoginShell   bool
	NoOrdinaryHome bool
}

// NodeKind is the final inspected object kind. Unsafe objects and symlinks are
// never accepted as a substitute for a declared directory or regular file.
type NodeKind string

const (
	NodeDirectory NodeKind = "directory"
	NodeFile      NodeKind = "file"
	NodeSymlink   NodeKind = "symlink"
	NodeSpecial   NodeKind = "special"
	NodeUnknown   NodeKind = "unknown"
)

// Filesystem is the bounded set of filesystem classifications relevant to
// storage admission. Unknown values are deliberately not projected.
type Filesystem string

const (
	FilesystemExt4    Filesystem = "ext4"
	FilesystemXFS     Filesystem = "xfs"
	FilesystemBtrfs   Filesystem = "btrfs"
	Filesystem9P      Filesystem = "9p"
	FilesystemOverlay Filesystem = "overlay"
	FilesystemNFS     Filesystem = "nfs"
	FilesystemCIFS    Filesystem = "cifs"
	FilesystemFUSE    Filesystem = "fuse"
	FilesystemUnknown Filesystem = "unknown"
)

// PathObservation comes from a descriptor/no-follow inspection. Actual paths,
// inode numbers, mount identifiers, and byte counts stay in this internal API
// and are never rendered by Report writers.
type PathObservation struct {
	Exists bool
	// AncestorsSafe proves every lexical ancestor was a root-owned directory
	// without group or world write permission. It intentionally says nothing
	// about the final object, whose exact ownership and mode are checked by the
	// declared path contract.
	AncestorsSafe  bool
	Kind           NodeKind
	UID            int
	GID            int
	Mode           uint32
	Filesystem     Filesystem
	AvailableBytes uint64
	MountID        uint64
	MountIDKnown   bool
	// Device and Inode identify the physical object observed through the
	// no-follow descriptor. Both remain internal and are used only to reject a
	// bind/alias of two distinct declared protected directories.
	Device      uint64
	DeviceKnown bool
	Inode       uint64
	// Backing evidence is derived from a bounded mountinfo snapshot and bound
	// back to this descriptor's mount ID and device. It is used only while
	// comparing declared protected directories; it is never a report value.
	BackingDevice uint64
	BackingPath   string
	BackingKnown  bool
}

// TreeObservation is a deliberately small seam for a fake probe. The real
// Linux probe carries out the exact verifier rather than trusting this bool.
type TreeObservation struct{ Valid bool }

// ReleaseLinkObservation is the no-follow observation of the one configured
// release activation link. Target remains inside the inspector and is never a
// report fact.
type ReleaseLinkObservation struct {
	Exists        bool
	AncestorsSafe bool
	IsSymlink     bool
	UID           int
	GID           int
	Inode         uint64
	Target        string
}

// Probe is the complete read-only host-observation boundary for this slice.
// Errors are intentionally opaque to Inspector and collapse to a fixed report
// result; implementations must not mutate host state.
type Probe interface {
	Host() (HostObservation, error)
	ServiceAccount(name string) (AccountObservation, error)
	Path(path string) (PathObservation, error)
	ReleaseLink(path string) (ReleaseLinkObservation, error)
	ReleaseTree(context.Context, string, []byte, []byte, setup.ReleaseManifest) (TreeObservation, error)
}
