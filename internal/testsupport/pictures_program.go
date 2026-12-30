package testsupport

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
)

// PicturesProgram puts something in the place of the program that converts previews.
// What it makes of a file is "a JPEG of " and the contents.
func PicturesProgram(t *testing.T) {
	t.Helper()
	program(t, media.PicturesProgram, `{ printf 'a JPEG of '; cat "$2"; } > "${3%%[*}"`)
}

// ConfineProgram puts something in the place of the program that takes rights away from
// those that open photos. It is for tests that start the gallery and open none.
func ConfineProgram(t *testing.T) {
	t.Helper()
	program(t, "carlina-confine", `test "$*" = --check`)
}

func program(t *testing.T, name, script string) {
	t.Helper()
	folder := t.TempDir()
	if err := os.WriteFile(filepath.Join(folder, name), []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", folder+string(os.PathListSeparator)+os.Getenv("PATH"))
}
