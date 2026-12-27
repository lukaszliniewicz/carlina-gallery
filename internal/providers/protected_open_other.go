//go:build !linux

package providers

import "os"

// openProviderRegularReference is the conservative portability fallback. It
// prechecks the path object and verifies the opened descriptor is the same
// regular file, so it never silently follows a direct or detected raced
// symlink. Linux uses O_NOFOLLOW|O_NONBLOCK to also make the tiny replacement
// window non-blocking for special files.
func openProviderRegularReference(path string, expected os.FileInfo) (*os.File, os.FileInfo, error) {
	candidate, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if !candidate.Mode().IsRegular() {
		return nil, nil, errProviderReferenceNotRegular
	}
	if !os.SameFile(expected, candidate) {
		return nil, nil, errProviderReferenceChanged
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, err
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
