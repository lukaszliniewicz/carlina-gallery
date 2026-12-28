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
	folder := t.TempDir()
	const script = "#!/bin/sh\n" + `{ printf 'a JPEG of '; cat "$2"; } > "${3%%[*}"` + "\n"
	if err := os.WriteFile(filepath.Join(folder, media.PicturesProgram), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", folder+string(os.PathListSeparator)+os.Getenv("PATH"))
}
