//go:build !linux

package source

// LoadPhotoDirectory is only supported on Linux, like all local sources.
func LoadPhotoDirectory(string, LocalRootOptions, ...string) (*LocalRoots, error) {
	return nil, ErrLocalUnsupported
}
