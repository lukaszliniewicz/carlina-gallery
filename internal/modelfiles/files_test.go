package modelfiles

import (
	"archive/zip"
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
	"strconv"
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
	files := New(filepath.Join(t.TempDir(), "models"), server.URL+"/")
	files.Client = server.Client()
	for _, name := range []string{"a", "b"} {
		hash := sha256.Sum256(published.contents[name])
		files.Files = append(files.Files, File{Name: name, Bytes: int64(len(published.contents[name])), SHA256: hex.EncodeToString(hash[:])})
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

// Only the part of the ZIP file with the model is fetched.
func TestAFileInsideAZIPFile(t *testing.T) {
	t.Parallel()
	model := bytes.Repeat([]byte("a model that tells faces apart "), 1000)
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	for name, contents := range map[string][]byte{"other": bytes.Repeat([]byte("something else"), 500), "model": model} {
		if part, err := writer.Create(name); err != nil {
			t.Fatal(err)
		} else if _, err := part.Write(contents); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	opened, err := zip.NewReader(bytes.NewReader(archive.Bytes()), int64(archive.Len()))
	if err != nil {
		t.Fatal(err)
	}
	at := slices.IndexFunc(opened.File, func(file *zip.File) bool { return file.Name == "model" })
	start, err := opened.File[at].DataOffset()
	if err != nil {
		t.Fatal(err)
	}
	size := int64(opened.File[at].CompressedSize64)
	first, last := strconv.FormatInt(start, 10), strconv.FormatInt(start+size-1, 10)

	published, files := newRelease(t)
	published.contents["all.zip"] = archive.Bytes()
	hash := sha256.Sum256(model)
	files.Files = []File{{Name: "model", Bytes: int64(len(model)), SHA256: hex.EncodeToString(hash[:]), In: &Member{"all.zip", start, size}}}
	there := func() []string {
		names, err := filepath.Glob(filepath.Join(files.Directory, "*"))
		if err != nil {
			t.Fatal(err)
		}
		for index := range names {
			names[index] = filepath.Base(names[index])
		}
		return names
	}
	fetch := func(want ...string) {
		t.Helper()
		published.asked = nil
		if err := files.Fetch(t.Context()); err != nil {
			t.Fatal(err)
		}
		contents, err := os.ReadFile(filepath.Join(files.Directory, "model"))
		if err != nil || !bytes.Equal(contents, model) || files.Check() != nil {
			t.Fatalf("%d bytes of the model, %v", len(contents), err)
		}
		if all, here := files.Sizes(); all != size || here != size {
			t.Errorf("%d of %d bytes, want %d", here, all, size)
		}
		if names := there(); !slices.Equal(names, []string{"model", "model.checked"}) || !slices.Equal(published.asked, want) {
			t.Errorf("files %q, asked for %q, want %q", names, published.asked, want)
		}
	}

	fetch("all.zip bytes=" + first + "-" + last)
	fetch()
	// What somebody has put there is another file.
	files.put(t, "model", []byte("something"))
	fetch("all.zip bytes=" + first + "-" + last)
	if err := files.Remove(); err != nil {
		t.Fatal(err)
	}
	files.put(t, "model.part", archive.Bytes()[start:start+10])
	if _, here := files.Sizes(); here != 10 {
		t.Errorf("%d bytes are there, want 10", here)
	}
	fetch("all.zip bytes=" + strconv.FormatInt(start+10, 10) + "-" + last)

	for name, change := range map[string]struct {
		change func()
		want   Problem
	}{
		"another ZIP file": {func() { published.contents["all.zip"] = bytes.Repeat([]byte{7}, archive.Len()) }, Damaged},
		"a server that only sends whole files": {func() {
			published.answer = func(writer http.ResponseWriter, _ *http.Request) bool {
				_, _ = writer.Write(archive.Bytes())
				return true
			}
		}, NoConnection},
	} {
		if err := files.Remove(); err != nil {
			t.Fatal(err)
		}
		change.change()
		var got Problem
		if err := files.Fetch(t.Context()); !errors.As(err, &got) || got != change.want || len(there()) != 0 {
			t.Errorf("%s: %v, files %q", name, err, there())
		}
		published.contents["all.zip"], published.answer = archive.Bytes(), nil
	}

	if _, err := computer.Look(t.TempDir()); err == nil { // Only Linux says how large its disk is.
		files.put(t, "model.part", archive.Bytes()[start:start+size])
		files.Files[0].Bytes = 1 << 60
		var got Problem
		if err := files.Fetch(t.Context()); !errors.As(err, &got) || got != NoRoom || !slices.Equal(there(), []string{"model.part"}) {
			t.Errorf("no room to unpack it: %v, files %q", err, there())
		}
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

func TestAfterARestartTheFilesAreThereAtOnce(t *testing.T) {
	t.Parallel()
	always := func(context.Context) (bool, error) { return true, nil }
	for name, test := range map[string]struct {
		change func(*testing.T, *Files)
		// Whether they can be used before somebody has read them, and what is fetched after that.
		atOnce bool
		asked  []string
	}{
		"nothing has changed": {func(*testing.T, *Files) {}, true, nil},
		"somebody has written to a file": {func(t *testing.T, files *Files) {
			files.put(t, "b", []byte("wrong"))
			writtenAt(t, files, "b", time.Now().Add(time.Hour))
		}, false, []string{"b "}},
		"a file is damaged and nothing shows it": {func(t *testing.T, files *Files) {
			before, err := os.Stat(filepath.Join(files.Directory, "b"))
			if err != nil {
				t.Fatal(err)
			}
			files.put(t, "b", []byte("wrong"))
			writtenAt(t, files, "b", before.ModTime())
		}, true, []string{"b "}},
		"there is no note": {func(t *testing.T, files *Files) {
			if err := os.Remove(files.notePath()); err != nil {
				t.Fatal(err)
			}
		}, false, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			published, before := newRelease(t)
			if err := before.Fetch(t.Context()); err != nil {
				t.Fatal(err)
			}
			published.asked = nil
			test.change(t, before)
			files := &Files{Directory: before.Directory, Address: before.Address, Files: before.Files, Client: before.Client}
			files.mutex.Lock() // Somebody reads them.
			if err := files.Check(); (err == nil) != test.atOnce {
				t.Errorf("at once: %v", err)
			}
			files.mutex.Unlock()
			if ready, err := NewFetching(files).Fetch(t.Context(), always); err != nil && !ready && !errors.Is(err, Damaged) {
				t.Fatal(err)
			} else if !ready {
				if files.Check() == nil {
					t.Error("a damaged file can be used")
				}
				if ready, err := NewFetching(files).Fetch(t.Context(), always); err != nil || !ready {
					t.Fatalf("the second attempt: %v, %v", ready, err)
				}
			}
			if err := files.Check(); err != nil || !slices.Equal(published.asked, test.asked) {
				t.Errorf("%v, asked for %q, want %q", err, published.asked, test.asked)
			}
			if err := files.Remove(); err != nil {
				t.Fatal(err)
			}
			if left, err := os.ReadDir(files.Directory); err != nil || len(left) > 0 {
				t.Errorf("%v is left, %v", left, err)
			}
		})
	}
}

func writtenAt(t *testing.T, files *Files, name string, when time.Time) {
	t.Helper()
	if err := os.Chtimes(filepath.Join(files.Directory, name), when, when); err != nil {
		t.Fatal(err)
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
	files := New(t.TempDir(), "https://files.example.com/", File{Name: "a", Bytes: 1})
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
