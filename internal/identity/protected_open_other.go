//go:build !linux

package identity

import "os"

// openProtectedCredentialReference is the portability fallback. It refuses a
// direct or detected-race symbolic link and validates the opened descriptor's
// identity and type before any read. Unlike the Linux/WSL2 opener, an attacker
// can still race a special file into the os.Open window, so non-Linux support
// must not be described as atomic no-follow or nonblocking protection.
func openProtectedCredentialReference(reference string, expected os.FileInfo) (*os.File, os.FileInfo, error) {
	candidate, err := os.Lstat(reference)
	if err != nil {
		return nil, nil, err
	}
	if !candidate.Mode().IsRegular() {
		return nil, nil, errProtectedCredentialReferenceNotRegular
	}
	if !os.SameFile(expected, candidate) {
		return nil, nil, errProtectedCredentialReferenceChanged
	}
	file, err := os.Open(reference)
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
		return nil, nil, errProtectedCredentialReferenceNotRegular
	}
	if !os.SameFile(expected, info) {
		_ = file.Close()
		return nil, nil, errProtectedCredentialReferenceChanged
	}
	return file, info, nil
}

// Non-Linux FileInfo does not expose a portable ctime. The common comparison
// still checks descriptor identity, mode, size, and mtime before returning.
func sameProtectedCredentialReferencePlatformMetadata(_, _ os.FileInfo) bool {
	return true
}
