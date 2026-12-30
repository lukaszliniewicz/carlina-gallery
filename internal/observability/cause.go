package observability

import (
	"errors"
	"io/fs"
	"net/textproto"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
)

var quoted = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)

// Cause says for a log what went wrong. It leaves out the names of files, the addresses
// of requests, and what a server has answered, which name people and their folders.
func Cause(err error) string {
	if err == nil {
		return ""
	}
	text := err.Error()
	for _, private := range privateParts(err) {
		escaped := strconv.Quote(private)
		for _, written := range []string{private, escaped[1 : len(escaped)-1]} {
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
		if err.Err != nil {
			// If an answer makes no sense, the error quotes from it.
			parts = append(parts, quoted.FindAllString(err.Err.Error(), -1)...)
		}
	case textproto.ProtocolError:
		parts = append(parts, string(err)) // it ends with a line of the answer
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
