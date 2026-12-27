//go:build linux

package identity

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// openProtectedCredentialReference opens an already-Lstat protected
// credential reference without following a raced symlink or blocking on a
// raced FIFO. O_NONBLOCK does not change regular-file reads on Linux, but
// prevents a substituted special file from hanging process startup.
func openProtectedCredentialReference(reference string, expected os.FileInfo) (*os.File, os.FileInfo, error) {
	fd, err := unix.Open(reference, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	file := os.NewFile(uintptr(fd), "credential-key-reference")
	if file == nil {
		_ = unix.Close(fd)
		return nil, nil, errProtectedCredentialReferenceOpen
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, nil, errProtectedCredentialReferenceNotRegular
	}
	if !os.SameFile(expected, info) {
		_ = file.Close()
		return nil, nil, errProtectedCredentialReferenceChanged
	}
	return file, info, nil
}

func sameProtectedCredentialReferencePlatformMetadata(first, second os.FileInfo) bool {
	firstStat, firstOK := first.Sys().(*syscall.Stat_t)
	secondStat, secondOK := second.Sys().(*syscall.Stat_t)
	if !firstOK || !secondOK {
		return false
	}
	return firstStat.Ctim.Sec == secondStat.Ctim.Sec && firstStat.Ctim.Nsec == secondStat.Ctim.Nsec
}
