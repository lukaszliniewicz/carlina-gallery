//go:build unix

package media

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func openProtectedCohortRaw(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("external RAW fixture must be a regular non-symlink file")
	}
	file := os.NewFile(uintptr(fd), "authorized-raw")
	if file == nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("external RAW fixture could not be opened")
	}
	return file, nil
}
