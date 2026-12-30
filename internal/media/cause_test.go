package media

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestCauseKeepsTheLastLineWithoutPathsAndNames(t *testing.T) {
	t.Parallel()
	output := []byte("a first line\n" +
		`VipsForeignLoad: "/tmp/a folder/source.heic" holds source.cr2[bitdepth=16]: /tmp/x/preview.v is not a known file format` + "\n\n")
	got := Cause(withCause(errors.New("failed"), errors.New("exit status 1"), output))
	want := `exit status 1: VipsForeignLoad: ... holds ...[bitdepth=16]: ... is not a known file format`
	if got != want {
		t.Errorf("cause = %q, want %q", got, want)
	}
	for said, want := range map[string]string{
		`cannot open '/tmp/a family holiday/source.heic'`:     `exit status 1: cannot open ...`,
		`cannot open "/tmp/a "family holiday"/source.heic"`:   `exit status 1: cannot open ...`,
		`cannot open '/tmp/Anna's family/source.heic': error`: `exit status 1: cannot open ...: error`,
		`cannot open "Anna's family/source.heic"`:             `exit status 1: cannot open ...`,
		`doesn't know 'heic'`:                                 `exit status 1: doesn't know 'heic'`,
	} {
		if got := Cause(withCause(errors.New("failed"), errors.New("exit status 1"), []byte(said))); got != want {
			t.Errorf("%s: cause = %q, want %q", said, got, want)
		}
	}
	long := Cause(withCause(errors.New("failed"), errors.New("exit status 1"), []byte(strings.Repeat("Ă©", 300))))
	if len(long) > causeLimit || !utf8.ValidString(long) {
		t.Errorf("cause of %d bytes: %q", len(long), long)
	}
	if got := Cause(errors.New("no tool")); got != "" {
		t.Errorf("cause = %q", got)
	}
}
