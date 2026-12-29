//go:build integration

package media

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// This runs in the image of the gallery, see scripts/test-image.sh.
func TestAProgramThatOpensPhotosCannotReachAnythingElse(t *testing.T) {
	if confineProgram() == "" {
		t.Skip("carlina-confine is only in the image")
	}
	files, err := Confinement(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	folder, err := privateFolder(t.TempDir(), "test")
	if err != nil {
		t.Fatal(err)
	}
	photo, secret := filepath.Join(folder, "photo"), filepath.Join(t.TempDir(), "secret")
	for _, path := range []string{photo, secret} {
		if err := os.WriteFile(path, []byte("text"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("CARLINA_TEST_SECRET", "secret")
	for _, test := range []struct {
		name, script string
		works, limit bool // limit needs Landlock.
	}{
		{"read the photo", `cat "$0"`, true, false},
		{"write next to it", `echo more > "$0.new" && mv "$0.new" "$0" && rm "$0"`, true, false},
		{"write a temporary file", `echo more > "$TMPDIR/file"`, true, false},
		{"read another file", `cat ` + secret, false, true},
		{"write elsewhere", `echo more > ` + secret + `.new`, false, true},
		{"look at the photos", `ls /photos /data /`, false, true},
		{"read about other programs", `cat /proc/$PPID/environ`, false, true},
		{"stop another program", `kill -0 $PPID`, false, false},
		{"connect to the database", `perl -e 'socket(my $s, 1, 1, 0) or die'`, false, false},
		{"connect to a network", `perl -e 'socket(my $s, 2, 1, 0) or die'`, false, false},
		{"see the settings", `test -n "$CARLINA_TEST_SECRET"`, false, false},
		{"go before others", `test "$(nice)" -lt 10`, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.limit && !files {
				t.Skip("this kernel has no Landlock")
			}
			if err := os.WriteFile(photo, []byte("text"), 0o600); err != nil {
				t.Fatal(err)
			}
			output, err := execCommandRunner{}.Run(t.Context(), "/bin/sh", "-c", test.script, photo)
			if works := err == nil; works != test.works {
				t.Errorf("works = %v: %v, %s", works, err, output)
			}
			if strings.Contains(string(output), "carlina-confine") {
				t.Errorf("the program was not started: %s", output)
			}
		})
	}
}
