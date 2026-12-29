package media

import (
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"
)

// causeLimit is how much of the words of a tool the log gets, in bytes.
const causeLimit = 200

// pathOrFileName matches a quoted path, or a word with a folder or with a file
// name extension. A path from the root can have quotes in it, so it ends with the last
// one.
var pathOrFileName = regexp.MustCompile(`["']/[^\n]*["']|"[^"\n]*[/\\][^"\n]*"|'[^'\n]*[/\\][^'\n]*'|[^\s"'():=,]*[/\\][^\s"'():,\[\]]*|[^\s"'():=,\[\]]+\.[A-Za-z][A-Za-z0-9]{0,4}\b`)

// toolFailure is a failure together with what the tool said about it. That is
// for the log of the operator only: the job keeps the code and the message.
type toolFailure struct {
	error
	cause string
}

func (failure toolFailure) Unwrap() error { return failure.error }

// withCause adds the error of a tool and its last line to a failure.
func withCause(failure, err error, output []byte) error {
	cause := err.Error()
	text := strings.TrimSpace(string(output))
	if last := strings.TrimSpace(text[strings.LastIndexByte(text, '\n')+1:]); last != "" {
		cause += ": " + last
	}
	cause = strings.ToValidUTF8(pathOrFileName.ReplaceAllString(cause, "..."), "")
	if len(cause) > causeLimit {
		end := causeLimit
		for !utf8.RuneStart(cause[end]) {
			end--
		}
		cause = cause[:end]
	}
	return toolFailure{error: failure, cause: cause}
}

// Cause is what a tool said about a failure, without paths and file names. It is
// empty when no tool was involved.
func Cause(err error) string {
	var failure toolFailure
	errors.As(err, &failure)
	return failure.cause
}
