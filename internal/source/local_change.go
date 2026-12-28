package source

import (
	"errors"
	"fmt"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
	"golang.org/x/sys/unix"
)

const (
	// trashFolder is where deleted photos go, in the folder that somebody chose. So
	// nothing has to be copied. It has the same folders and names as the photos had,
	// so that a file can be found without the gallery.
	trashFolder = ".carlina-trash"
	// partSuffix marks a file that is still being written. Nextcloud leaves such
	// files alone too.
	partSuffix = ".part"

	maximumLocalNameBytes = 255
)

// CannotChange says why the gallery cannot change something in a folder.
type CannotChange = sourcemutation.CannotChange

// numbered puts a number into the name of a file, because the name is taken. The
// first number stands for the name as it is.
func numbered(name string, number int) string {
	if number == 1 {
		return name
	}
	extension := path.Ext(name)
	if extension == name { // a hidden file
		extension = ""
	}
	addition := fmt.Sprintf(" (%d)%s", number, extension)
	stem := strings.TrimSuffix(name, extension)
	for len(stem)+len(addition) > maximumLocalNameBytes && stem != "" {
		_, last := utf8.DecodeLastRuneInString(stem)
		stem = stem[:len(stem)-last]
	}
	return stem + addition
}

// cannotChange gives the reason for an error if there is one that somebody can do
// something about.
func cannotChange(err error) error {
	reason := ""
	var known *CannotChange
	switch {
	case err == nil, errors.Is(err, sourcemutation.ErrTaken), errors.As(err, &known):
		return err
	case errors.Is(err, ErrChanged), errors.Is(err, ErrNotFound):
		reason = sourcemutation.FileChanged
	case errors.Is(err, unix.EROFS):
		reason = sourcemutation.FolderReadOnly
	case errors.Is(err, unix.EACCES), errors.Is(err, unix.EPERM), errors.Is(err, ErrLocalUnsafe):
		reason = sourcemutation.FolderNotPermitted
	case errors.Is(err, unix.ENOSPC), errors.Is(err, unix.EDQUOT):
		reason = sourcemutation.DiskFull
	case errors.Is(err, unix.EINVAL), errors.Is(err, unix.ENOSYS), errors.Is(err, unix.EOPNOTSUPP), errors.Is(err, unix.EXDEV):
		reason = sourcemutation.DriveUnsuitable
	default:
		return err
	}
	return &CannotChange{Reason: reason, Cause: err}
}
