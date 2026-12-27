package observability

import (
	"errors"
	"io/fs"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// Cause says for a log what went wrong. It leaves out the names of files and the
// addresses of requests, which name people and their folders.
func Cause(err error) string {
	if err == nil {
		return ""
	}
	text := err.Error()
	for _, private := range privateParts(err) {
		quoted := strconv.Quote(private)
		for _, written := range []string{private, quoted[1 : len(quoted)-1]} {
			if written != "" {
				text = strings.ReplaceAll(text, written, "...")
			}
		}
	}
	return text
}

func privateParts(err error) (parts []string) {
	switch err := err.(type) { //nolint:errorlint // every error of the chain is looked at
	case *url.Error:
		parts = append(parts, err.URL)
	case *fs.PathError:
		parts = append(parts, err.Path)
	case *os.LinkError:
		parts = append(parts, err.Old, err.New)
	}
	if several, ok := err.(interface{ Unwrap() []error }); ok { //nolint:errorlint
		for _, one := range several.Unwrap() {
			parts = append(parts, privateParts(one)...)
		}
	} else if one := errors.Unwrap(err); one != nil {
		parts = append(parts, privateParts(one)...)
	}
	return parts
}
