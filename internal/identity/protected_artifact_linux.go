//go:build linux

package identity

import (
	"os"

	"golang.org/x/sys/unix"
)

func createProtectedArtifact(reference string) (*os.File, error) {
	fd, err := unix.Open(reference,
		unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK,
		0o600)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), "protected-artifact")
	if file == nil {
		_ = unix.Close(fd)
		return nil, errProtectedCredentialReferenceOpen
	}
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

// syncProtectedArtifactDirectory makes the just-created name durable after the
// proof file itself has been closed. O_NOFOLLOW rejects a symlink in the final
// parent-directory component, so the durability operation does not silently
// follow a path swapped after the proof write.
func syncProtectedArtifactDirectory(directory string) error {
	fd, err := unix.Open(directory, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	if err := unix.Fsync(fd); err != nil {
		_ = unix.Close(fd)
		return err
	}
	return unix.Close(fd)
}
