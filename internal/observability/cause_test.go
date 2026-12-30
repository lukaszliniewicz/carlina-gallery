package observability

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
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
		"a file with quotation marks in a request": {
			&url.Error{Op: "Put", URL: "https://cloud.example.com/anna", Err: &fs.PathError{Op: "read", Path: `/spool/"anna"/source`, Err: refused}},
			`Put "...": read ...: connection refused`,
		},
		"a file with one of them, and an answer": {
			&url.Error{Op: "Put", URL: "https://cloud.example.com/anna", Err: errors.Join(&fs.PathError{Op: "read", Path: `/spool/5"/anna`, Err: refused}, errors.New(`malformed "anna.jpg"`))},
			`Put "...": read ...: connection refused` + "\nmalformed ...",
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

// A server that is broken, or none for the web at all, can answer with anything.
func TestCauseLeavesOutWhatAServerAnswers(t *testing.T) {
	for name, test := range map[string]struct{ answer, want string }{
		"another address":  {"HTTP/1.1 302 Found\r\nLocation: https://cloud.example.com:anna/Family\r\n\r\n", "Location header"},
		"no answer at all": {"anna.jpg\r\n\r\n", "malformed HTTP response"},
		"no number":        {"HTTP/1.1 anna photos\r\n\r\n", "malformed HTTP status code"},
		"a header":         {"HTTP/1.1 200 OK\r\nFamily of anna\r\n\r\n", "..."},
		"a first header":   {"HTTP/1.1 200 OK\r\n  anna: 1\r\n\r\n", "..."},
		"a length":         {"HTTP/1.1 200 OK\r\nContent-Length: anna\r\n\r\n", "bad Content-Length"},
	} {
		t.Run(name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			go func() {
				connection, err := listener.Accept()
				if err != nil {
					return
				}
				defer connection.Close()
				_, _ = connection.Read(make([]byte, 4096))
				_, _ = connection.Write([]byte(test.answer))
			}()
			answer, err := http.Get("http://" + listener.Addr().String() + "/anna") //nolint:noctx // it answers at once
			if err == nil {
				answer.Body.Close()
				t.Fatal("this is no answer")
			}
			if !strings.Contains(strings.ReplaceAll(err.Error(), "/anna", ""), "anna") {
				t.Fatalf("the error says nothing about the answer: %v", err)
			}
			if got := Cause(err); strings.Contains(got, "anna") || !strings.Contains(got, test.want) {
				t.Errorf("%s", got)
			}
		})
	}
}
