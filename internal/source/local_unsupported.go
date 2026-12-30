//go:build !linux

package source

import (
	"context"
	"io"
)

// Folders on the server need Linux. Elsewhere the program builds, for work on
// its other parts.
type localFolder struct {
	identity string
	silent   bool
}

func openLocalFolder(string, string) (*localFolder, error) { return nil, ErrLocalUnsupported }

func (*localFolder) Close() {}
func (*localFolder) list(context.Context, string, bool) ([]LocalEntry, error) {
	return nil, ErrLocalUnsupported
}
func (*localFolder) open(string) (*localFile, error) { return nil, ErrLocalUnsupported }
func (*localFolder) look(string) (LocalEntry, error) { return LocalEntry{}, ErrLocalUnsupported }
func (*localFolder) at(string) (LocalEntry, error)   { return LocalEntry{}, ErrLocalUnsupported }
func (*localFolder) names(string) ([]string, error)  { return nil, ErrLocalUnsupported }
func (*localFolder) walk(context.Context, string, func(LocalEntry) error) error {
	return ErrLocalUnsupported
}
func (*localFolder) makeFolder(string) (LocalEntry, error) { return LocalEntry{}, ErrLocalUnsupported }
func (*localFolder) removeFolder(string) error             { return ErrLocalUnsupported }
func (*localFolder) free(string, []string) (string, error) { return "", ErrLocalUnsupported }
func (*localFolder) move(context.Context, string, string, string) (LocalEntry, error) {
	return LocalEntry{}, ErrLocalUnsupported
}
func (*localFolder) putBack(string, string) error { return ErrLocalUnsupported }
func (*localFolder) openInTrash(context.Context, string) (*fileInTrash, error) {
	return nil, ErrLocalUnsupported
}
func (*localFolder) tidyTrash(string)                 {}
func (*localFolder) removePart(string) error          { return ErrLocalUnsupported }
func (*localFolder) tryChanges(context.Context) error { return ErrLocalUnsupported }
func (*localFolder) add(string, string, io.Reader, func(LocalEntry, string) error) error {
	return ErrLocalUnsupported
}

type folderWatches struct{}

func watchFolders(func()) (*folderWatches, error)     { return nil, ErrLocalUnsupported }
func (*folderWatches) add(*localFolder, string) error { return ErrLocalUnsupported }
func (*folderWatches) forget()                        {}
func (*folderWatches) close()                         {}

type fileInTrash struct{}

func (*fileInTrash) SHA256() string { return "" }
func (*fileInTrash) Delete() error  { return ErrLocalUnsupported }
func (*fileInTrash) Close()         {}

type localFile struct {
	io.ReadCloser
	entry LocalEntry
}

func (*localFile) section(int64, int64) error { return ErrLocalUnsupported }

func localMountBackedDirectoriesOverlap(string, string, *localFolder) (bool, error) {
	return false, nil
}

func localPathIdentity(string) string { return "" }
