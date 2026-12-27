//go:build !linux

package source

func openLocalRoot(string) (localRootHandle, string, error) {
	return nil, "", ErrLocalUnsupported
}

// Namespace mount backing aliases are a Linux-specific concern. Non-Linux
// builds retain the canonical-path and directory-identity overlap checks in
// local_roots.go and reject all actual local readers as unsupported.
func localMountBackedDirectoriesOverlap(string, string, localRootHandle) (bool, error) {
	return false, nil
}
