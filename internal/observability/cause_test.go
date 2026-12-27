package observability

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"syscall"
	"testing"
)

func TestCauseLeavesOutNamesAndAddresses(t *testing.T) {
	refused := errors.New("connection refused")
	for name, test := range map[string]struct {
		err  error
		want string
	}{
		"nothing": {nil, ""},
		"a request": {
			fmt.Errorf("read the original: %w", &url.Error{Op: "Get", URL: "https://cloud.example.com/remote.php/dav/files/anna/Family/a%20b.jpg", Err: refused}),
			`read the original: Get "...": connection refused`,
		},
		"a file": {
			fmt.Errorf("stage: %w", &fs.PathError{Op: "write", Path: "/photos/anna/wedding.jpg", Err: refused}),
			"stage: write ...: connection refused",
		},
		"a name that is quoted elsewhere": {
			fmt.Errorf("open %q: %w", "/photos/\"anna\".jpg", &fs.PathError{Op: "open", Path: "/photos/\"anna\".jpg", Err: refused}),
			`open "...": open ...: connection refused`,
		},
		"two errors at once": {
			errors.Join(&os.LinkError{Op: "link", Old: "/spool/half", New: "/spool/whole", Err: syscall.EEXIST}, refused),
			"link ... ...: " + syscall.EEXIST.Error() + "\nconnection refused",
		},
	} {
		if got := Cause(test.err); got != test.want {
			t.Errorf("%s: %q, want %q", name, got, test.want)
		}
	}
}
