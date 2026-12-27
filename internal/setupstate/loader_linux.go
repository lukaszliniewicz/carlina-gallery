//go:build linux

package setupstate

import (
	"io"
	"os"
	"path"
	"strconv"
	"strings"

	"crypto/ed25519"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupcheck"
	"golang.org/x/sys/unix"
)

const (
	installedSetupPath      = "/etc/carlina-gallery/setup.json"
	maxStateDocumentBytes   = 256 << 10
	maxReleaseManifestBytes = 1 << 20
	setupStateDocumentMode  = 0o600
	releaseEnvelopeFileMode = 0o644
)

type expectedOwner struct {
	uid int
	gid int
}

type protectedFileIdentity struct {
	mode      uint32
	uid       int
	gid       int
	device    uint64
	inode     uint64
	size      int64
	mtimeSec  int64
	mtimeNsec int64
	ctimeSec  int64
	ctimeNsec int64
}

func loadInstalled(target setupcheck.ReleaseTarget) Result {
	return loadAtForOwner(installedSetupPath, target, expectedOwner{}, true)
}

// loadAt is the private test seam for a complete temporary installed state.
// Production has no corresponding custom-path entrypoint.
func loadAt(setupPath string, target setupcheck.ReleaseTarget) Result {
	return loadAtForOwner(setupPath, target, expectedOwner{uid: os.Geteuid(), gid: os.Getegid()}, false)
}

// loadAtForOwner mirrors the release-tree test seam. It permits unprivileged
// temporary fixtures while keeping production fixed to root:root and a safe
// complete ancestor chain.
func loadAtForOwner(setupPath string, target setupcheck.ReleaseTarget, owner expectedOwner, requireSafeAncestors bool) Result {
	result := Result{Input: setupcheck.Input{ReleaseTarget: target}, Code: LoadInstallationUnavailable}

	installationBytes, ok := readProtectedFile(setupPath, setupStateDocumentMode, maxStateDocumentBytes, owner, requireSafeAncestors, nil)
	if !ok {
		return result
	}
	installation, err := setup.ParseInstallationDocument(installationBytes)
	if err != nil {
		return result
	}
	result.Input.Installation = installation
	result.Code = LoadReleaseStateUnavailable

	stateBytes, ok := readProtectedFile(installation.ReleaseStateFile, setupStateDocumentMode, maxStateDocumentBytes, owner, requireSafeAncestors, nil)
	if !ok {
		return result
	}
	state, err := setup.ParseReleaseState(stateBytes)
	if err != nil {
		return result
	}
	result.Input.ReleaseState = state
	result.Code = LoadLocalRootsUnavailable

	localRootsBytes, ok := readProtectedFile(installation.LocalRootManifestFile, setupStateDocumentMode, maxStateDocumentBytes, owner, requireSafeAncestors, nil)
	if !ok {
		return result
	}
	localRoots, err := setup.ParseLocalRootManifestDocument(localRootsBytes)
	if err != nil {
		return result
	}
	result.Input.LocalRootManifest = localRoots
	result.Code = LoadReleaseEnvelopeUnavailable

	revision, selected := selectedRevision(state, target)
	if !selected {
		return result
	}
	manifestPath := path.Join(installation.ReleaseRoot, revision, setup.ReleaseManifestFilename)
	manifestBytes, ok := readProtectedFile(manifestPath, releaseEnvelopeFileMode, maxReleaseManifestBytes, owner, requireSafeAncestors, nil)
	if !ok {
		return result
	}
	manifest, err := setup.ParseReleaseManifest(manifestBytes)
	if err != nil {
		return result
	}
	signaturePath := path.Join(installation.ReleaseRoot, revision, setup.ReleaseManifestSignatureFilename)
	signature, ok := readProtectedFile(signaturePath, releaseEnvelopeFileMode, ed25519.SignatureSize, owner, requireSafeAncestors, nil)
	if !ok || len(signature) != ed25519.SignatureSize {
		return result
	}

	result.Input.ReleaseManifest = manifest
	result.Input.ReleaseSignature = signature
	result.Code = LoadReady
	return result
}

func selectedRevision(state setup.ReleaseState, target setupcheck.ReleaseTarget) (string, bool) {
	if target == "" {
		target = setupcheck.ReleaseTargetAuto
	}
	switch target {
	case setupcheck.ReleaseTargetAuto:
		if state.Current != nil {
			return state.Current.Revision, true
		}
		if state.Candidate != nil {
			return state.Candidate.Revision, true
		}
	case setupcheck.ReleaseTargetCurrent:
		if state.Current != nil {
			return state.Current.Revision, true
		}
	case setupcheck.ReleaseTargetCandidate:
		if state.Candidate != nil {
			return state.Candidate.Revision, true
		}
	}
	return "", false
}

// readProtectedFile opens every component using descriptor-relative no-follow
// resolution. The final O_PATH descriptor is verified before and after its
// bounded read, so a replacement or metadata mutation cannot become accepted
// authority. No path or syscall detail escapes this boolean boundary.
func readProtectedFile(name string, exactMode uint32, maximum int64, owner expectedOwner, requireSafeAncestors bool, beforeRead func()) ([]byte, bool) {
	fd, ok := openProtectedPath(name, owner, requireSafeAncestors)
	if !ok {
		return nil, false
	}
	defer unix.Close(fd)

	before, ok := protectedIdentity(fd)
	if !ok || !validProtectedFile(before, exactMode, maximum, owner) {
		return nil, false
	}
	if beforeRead != nil {
		beforeRead()
	}
	readFD, err := unix.Open("/proc/self/fd/"+strconv.Itoa(fd), unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, false
	}
	file := os.NewFile(uintptr(readFD), "protected-setup-state")
	if file == nil {
		_ = unix.Close(readFD)
		return nil, false
	}
	readIdentity, readIdentityOK := protectedIdentity(readFD)
	contents, readErr := io.ReadAll(io.LimitReader(file, maximum+1))
	closeErr := file.Close()
	after, afterOK := protectedIdentity(fd)
	return contents, readIdentityOK && readErr == nil && closeErr == nil && afterOK && sameProtectedIdentity(before, readIdentity) &&
		sameProtectedIdentity(before, after) && int64(len(contents)) == before.size && int64(len(contents)) <= maximum
}

// openProtectedPath starts at / even for test fixtures. In production every
// ancestor is root-owned and cannot be group/world writable; the test seam can
// opt out only because temporary directories are intentionally user-owned.
func openProtectedPath(name string, owner expectedOwner, requireSafeAncestors bool) (int, bool) {
	if name == "" || !strings.HasPrefix(name, "/") || strings.Contains(name, "\x00") {
		return -1, false
	}
	cleaned := strings.TrimPrefix(name, "/")
	if cleaned == "" || strings.Contains(cleaned, "//") || strings.HasSuffix(cleaned, "/") {
		return -1, false
	}
	segments := strings.Split(cleaned, "/")
	for _, segment := range segments {
		if segment == "" || segment == "." || segment == ".." {
			return -1, false
		}
	}

	fd, err := unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return -1, false
	}
	if requireSafeAncestors && !safeProtectedAncestor(fd, owner) {
		_ = unix.Close(fd)
		return -1, false
	}
	for index, segment := range segments {
		next, openErr := unix.Openat(fd, segment, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		_ = unix.Close(fd)
		if openErr != nil {
			return -1, false
		}
		identity, identityOK := protectedIdentity(next)
		if !identityOK || identity.mode&unix.S_IFMT == unix.S_IFLNK {
			_ = unix.Close(next)
			return -1, false
		}
		if index < len(segments)-1 {
			if identity.mode&unix.S_IFMT != unix.S_IFDIR || (requireSafeAncestors && !safeProtectedDirectory(identity, owner)) {
				_ = unix.Close(next)
				return -1, false
			}
		}
		fd = next
	}
	return fd, true
}

func safeProtectedAncestor(fd int, owner expectedOwner) bool {
	identity, ok := protectedIdentity(fd)
	return ok && safeProtectedDirectory(identity, owner)
}

func safeProtectedDirectory(identity protectedFileIdentity, owner expectedOwner) bool {
	return identity.mode&unix.S_IFMT == unix.S_IFDIR && identity.uid == owner.uid && identity.mode&0o022 == 0
}

func validProtectedFile(identity protectedFileIdentity, exactMode uint32, maximum int64, owner expectedOwner) bool {
	return maximum >= 0 && identity.mode&unix.S_IFMT == unix.S_IFREG && identity.mode&0o7777 == exactMode &&
		identity.uid == owner.uid && identity.gid == owner.gid && identity.inode != 0 && identity.size >= 0 && identity.size <= maximum
}

func protectedIdentity(fd int) (protectedFileIdentity, bool) {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil || stat.Ino == 0 {
		return protectedFileIdentity{}, false
	}
	return protectedFileIdentity{
		mode: uint32(stat.Mode), uid: int(stat.Uid), gid: int(stat.Gid), device: uint64(stat.Dev), inode: stat.Ino, size: stat.Size,
		mtimeSec: stat.Mtim.Sec, mtimeNsec: stat.Mtim.Nsec, ctimeSec: stat.Ctim.Sec, ctimeNsec: stat.Ctim.Nsec,
	}, true
}

func sameProtectedIdentity(first, second protectedFileIdentity) bool {
	return first.mode == second.mode && first.uid == second.uid && first.gid == second.gid && first.device == second.device &&
		first.inode == second.inode && first.size == second.size && first.mtimeSec == second.mtimeSec && first.mtimeNsec == second.mtimeNsec &&
		first.ctimeSec == second.ctimeSec && first.ctimeNsec == second.ctimeNsec
}
