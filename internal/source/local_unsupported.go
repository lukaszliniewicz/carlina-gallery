//go:build !linux

package source

import "io"

// Folders on the server need Linux. Elsewhere the program builds, for work on
// its other parts.
type localFolder struct{ identity string }

func openLocalFolder(string, string) (*localFolder, error) { return nil, ErrLocalUnsupported }

func (*localFolder) Close()                                  {}
func (*localFolder) list(string, bool) ([]LocalEntry, error) { return nil, ErrLocalUnsupported }
func (*localFolder) open(string) (*localFile, error)         { return nil, ErrLocalUnsupported }

type localFile struct {
	io.ReadCloser
	entry LocalEntry
}

func (*localFile) section(int64, int64) error { return ErrLocalUnsupported }

func localMountBackedDirectoriesOverlap(string, string, *localFolder) (bool, error) {
	return false, nil
}

func localPathIdentity(string) string { return "" }
