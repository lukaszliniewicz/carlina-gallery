//go:build !linux

package identity

import "os"

func createProtectedArtifact(reference string) (*os.File, error) {
	return os.OpenFile(reference, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
}

// syncProtectedArtifactDirectory is a deliberate no-op outside Linux. Those
// platforms retain the existing file-content fsync and no-clobber guarantees,
// but do not claim Linux's no-follow directory durability check.
func syncProtectedArtifactDirectory(string) error {
	return nil
}
