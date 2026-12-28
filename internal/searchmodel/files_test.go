package searchmodel

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/computer"
)

// release is a server with two small files instead of the real ones. It notes what is
// asked, and answer can take over.
type release struct {
	contents map[string][]byte
	asked    []string
	answer   func(http.ResponseWriter, *http.Request) bool
}

func (release *release) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	name := filepath.Base(request.URL.Path)
	release.asked = append(release.asked, name+" "+request.Header.Get("Range"))
	if release.answer != nil && release.answer(writer, request) {
		return
	}
	http.ServeContent(writer, request, name, time.Time{}, bytes.NewReader(release.contents[name]))
}

func newRelease(t *testing.T) (*release, *Files) {
	t.Helper()
	published := &release{contents: map[string][]byte{"a": bytes.Repeat([]byte("pictures"), 1000), "b": []byte("texts")}}
	server := httptest.NewServer(published)
	t.Cleanup(server.Close)
	files := NewFiles(filepath.Join(t.TempDir(), "models"))
	files.Address, files.Client, files.Files = server.URL+"/", server.Client(), nil
	for _, name := range []string{"a", "b"} {
		hash := sha256.Sum256(published.contents[name])
		files.Files = append(files.Files, File{name, int64(len(published.contents[name])), hex.EncodeToString(hash[:])})
	}
	return published, files
}

func (files *Files) put(t *testing.T, name string, contents []byte) {
	t.Helper()
	if err := errors.Join(os.MkdirAll(files.Directory, 0o700), os.WriteFile(filepath.Join(files.Directory, name), contents, 0o600)); err != nil {
		t.Fatal(err)
	}
}

func TestADownloadGoesOnWhereItStopped(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		prepare func(*testing.T, *release, *Files)
		asked   []string
	}{
		"nothing is there": {func(*testing.T, *release, *Files) {}, []string{"a ", "b "}},
		"a part is there": {func(t *testing.T, published *release, files *Files) {
			files.put(t, "a.part", published.contents["a"][:3000])
		}, []string{"a bytes=3000-", "b "}},
		"somebody has copied the files": {func(t *testing.T, published *release, files *Files) {
			files.put(t, "a", published.contents["a"])
			files.put(t, "b", published.contents["b"][:2])
		}, []string{"b bytes=2-"}},
		"the server only sends whole files": {func(t *testing.T, published *release, files *Files) {
			files.put(t, "a.part", published.contents["a"][:3000])
			published.answer = func(writer http.ResponseWriter, request *http.Request) bool {
				_, _ = writer.Write(published.contents[filepath.Base(request.URL.Path)])
				return true
			}
		}, []string{"a bytes=3000-", "b "}},
		"the connection breaks": {func(_ *testing.T, published *release, _ *Files) {
			published.answer = func(writer http.ResponseWriter, _ *http.Request) bool {
				if len(published.asked) > 1 {
					return false
				}
				writer.Header().Set("Content-Length", "8000")
				_, _ = writer.Write(published.contents["a"][:5000])
				return true
			}
		}, []string{"a ", "a bytes=5000-", "b "}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			published, files := newRelease(t)
			test.prepare(t, published, files)
			if err := files.Check(); !errors.Is(err, ErrMissing) {
				t.Fatalf("before the download: %v", err)
			}
			if err := files.Fetch(t.Context()); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(published.asked, test.asked) {
				t.Errorf("asked for %q, want %q", published.asked, test.asked)
			}
			// Another process has to look for itself.
			if err := (&Files{Directory: files.Directory, Files: files.Files}).Check(); err != nil {
				t.Error(err)
			}
			if all, here := files.Sizes(); all != 8005 || here != all {
				t.Errorf("%d of %d bytes", here, all)
			}
			if err := files.Remove(); err != nil || !errors.Is(files.Check(), ErrMissing) {
				t.Errorf("after they were removed: %v", err)
			}
		})
	}
}

func TestCheckedFilesAreThereForEverybodyAtOnce(t *testing.T) {
	t.Parallel()
	published, files := newRelease(t)
	for name, contents := range published.contents {
		files.put(t, name, contents)
	}
	files.mutex.Lock()
	if err := files.Check(); !errors.Is(err, ErrMissing) {
		t.Fatalf("while somebody else reads them: %v", err)
	}
	files.mutex.Unlock()
	if err := files.Check(); err != nil {
		t.Fatal(err)
	}
	// A provider that seems to be missing for a moment would stay out of use until the next check.
	files.mutex.Lock()
	defer files.mutex.Unlock()
	if err := files.Check(); err != nil {
		t.Fatalf("checked files are missing while somebody else looks at them: %v", err)
	}
}

func TestADownloadSaysWhatIsWrong(t *testing.T) {
	t.Parallel()
	published, files := newRelease(t)
	problem := func(want Problem) {
		t.Helper()
		var got Problem
		if err := files.Fetch(t.Context()); !errors.As(err, &got) || got != want {
			t.Errorf("%v, want %s", err, want)
		}
	}
	published.answer = func(writer http.ResponseWriter, request *http.Request) bool {
		http.NotFound(writer, request)
		return true
	}
	problem(NoConnection)
	published.answer = nil

	right := published.contents["a"]
	published.contents["a"] = bytes.Repeat([]byte("mistakes"), 1000)
	problem(Damaged)
	if _, here := files.Sizes(); here != 0 {
		t.Errorf("%d bytes of the damaged file are kept", here)
	}
	published.contents["a"] = right

	if _, err := computer.Look(t.TempDir()); err == nil { // Only Linux says how large its disk is.
		files.Files[1].Bytes = 1 << 60
		problem(NoRoom)
		if _, here := files.Sizes(); here != int64(len(right)) {
			t.Errorf("%d bytes are there, want those of the first file", here)
		}
	}

	stopped, stop := context.WithCancel(t.Context())
	stop()
	if err := files.Fetch(stopped); !errors.Is(err, context.Canceled) {
		t.Errorf("a download that was stopped: %v", err)
	}
}

func TestTheFilesComeFromSafeAddresses(t *testing.T) {
	t.Parallel()
	files := NewFiles(t.TempDir())
	for address, allowed := range map[string]bool{"https://files.example.com/a": true, "http://files.example.com/a": false} {
		if err := files.Client.CheckRedirect(httptest.NewRequest(http.MethodGet, address, nil), nil); (err == nil) != allowed {
			t.Errorf("sent on to %s: %v", address, err)
		}
	}
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	files.Address = server.URL + "/"
	if err := files.Fetch(t.Context()); err == nil || errors.Is(err, NotPossible) {
		t.Errorf("an address in the own network: %v", err)
	}
}
