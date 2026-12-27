//go:build linux

package providers

import (
	"os"

	"golang.org/x/sys/unix"
)

// openProviderRegularReference opens an already-Lstat regular provider
// reference without following a raced symlink or blocking on a raced FIFO.
// O_NONBLOCK has no effect on ordinary regular files on Linux; it prevents a
// hostile replacement special file from turning configuration validation into
// an uninterruptible open.
func openProviderRegularReference(path string, expected os.FileInfo) (*os.File, os.FileInfo, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	file := os.NewFile(uintptr(fd), "provider-reference")
	if file == nil {
		_ = unix.Close(fd)
		return nil, nil, errProviderReferenceOpen
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, nil, errProviderReferenceNotRegular
	}
	if !os.SameFile(expected, info) {
		_ = file.Close()
		return nil, nil, errProviderReferenceChanged
	}
	return file, info, nil
}
