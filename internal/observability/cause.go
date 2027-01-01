package observability

import (
	"errors"
	"io/fs"
	"net/textproto"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

var quoted = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)

// Cause says for a log what went wrong. It leaves out the names of files, the addresses
// of requests and of the database, and what a server has answered, which name people and
// their folders.
func Cause(err error) string {
	if err == nil {
		return ""
	}
	var connection *pgconn.ConnectError
	if errors.As(err, &connection) {
		return "the database cannot be reached"
	}
	parts, answers := privateParts(err)
	text := without(err.Error(), parts)
	for _, answer := range answers {
		text = without(text, quoted.FindAllString(without(answer, parts), -1))
	}
	return text
}

// without leaves out some parts of a text, also where they are written in quotation
// marks. The longest go first, because one of them can be in another.
func without(text string, parts []string) string {
	parts = slices.SortedStableFunc(slices.Values(parts), func(a, b string) int { return len(b) - len(a) })
	for _, part := range parts {
		escaped := strconv.Quote(part)
		for _, written := range []string{part, escaped[1 : len(escaped)-1]} {
			if written != "" {
				text = strings.ReplaceAll(text, written, "...")
			}
		}
	}
	return text
}

// privateParts returns the names and addresses of an error, and the texts that quote
// from the answer of a server if that makes no sense.
func privateParts(err error) (parts, answers []string) {
	switch err := err.(type) { //nolint:errorlint // every error of the chain is looked at
	case *url.Error:
		parts = append(parts, err.URL)
		if err.Err != nil {
			answers = append(answers, err.Err.Error())
		}
	case textproto.ProtocolError:
		parts = append(parts, string(err)) // it ends with a line of the answer
	case *fs.PathError:
		parts = append(parts, err.Path)
	case *os.LinkError:
		parts = append(parts, err.Old, err.New)
	}
	var within []error
	if several, ok := err.(interface{ Unwrap() []error }); ok { //nolint:errorlint
		within = several.Unwrap()
	} else if one := errors.Unwrap(err); one != nil {
		within = []error{one}
	}
	for _, one := range within {
		more, also := privateParts(one)
		parts, answers = append(parts, more...), append(answers, also...)
	}
	return parts, answers
}
