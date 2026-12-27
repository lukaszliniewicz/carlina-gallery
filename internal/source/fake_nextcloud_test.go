package source

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
)

// FakeNextcloud is the files of one person, with the rules for IDs and ETags of
// a real server: an ID stays when something moves, and a change gives new ETags
// to the file and to all folders above it. A folder that moves keeps its own.
type FakeNextcloud struct {
	// Fault, if set, is asked before every request: "list" or "open" and the path.
	Fault func(request, path string) error

	mu       sync.Mutex
	files    map[string]*fakeFile
	lastID   int
	lastETag int
	requests []string
}

type fakeFile struct {
	id, etag   string
	folder     bool
	content    []byte
	modifiedAt time.Time
}

func NewFakeNextcloud(folders ...string) *FakeNextcloud {
	cloud := &FakeNextcloud{files: make(map[string]*fakeFile)}
	cloud.files["/"] = &fakeFile{id: "1", etag: `"1"`, folder: true}
	cloud.lastID, cloud.lastETag = 1, 1
	for _, folder := range folders {
		cloud.Mkdir(folder)
	}
	return cloud
}

func (cloud *FakeNextcloud) touch(name string) {
	cloud.lastETag++
	for {
		if file, exists := cloud.files[name]; exists {
			file.etag = fmt.Sprintf(`"%d"`, cloud.lastETag)
		}
		if name == "/" {
			return
		}
		name = path.Dir(name)
	}
}

func (cloud *FakeNextcloud) add(name string, file *fakeFile) {
	if parent := path.Dir(name); cloud.files[parent] == nil {
		cloud.add(parent, &fakeFile{folder: true})
	}
	if old := cloud.files[name]; old != nil {
		file.id = old.id
	} else {
		cloud.lastID++
		file.id = fmt.Sprint(cloud.lastID)
	}
	cloud.files[name] = file
	cloud.touch(name)
}

func (cloud *FakeNextcloud) Mkdir(name string) {
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	if cloud.files[name] == nil {
		cloud.add(name, &fakeFile{folder: true})
	}
}

// Put saves a file. One that is there already keeps its ID.
func (cloud *FakeNextcloud) Put(name string, content []byte, modifiedAt time.Time) {
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	cloud.add(name, &fakeFile{content: content, modifiedAt: modifiedAt.UTC().Truncate(time.Second)})
}

func (cloud *FakeNextcloud) Remove(name string) {
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	for _, inside := range cloud.inside(name) {
		delete(cloud.files, inside)
	}
	cloud.touch(path.Dir(name))
}

func (cloud *FakeNextcloud) Move(from, to string) {
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	moved := make(map[string]*fakeFile)
	for _, inside := range cloud.inside(from) {
		moved[to+strings.TrimPrefix(inside, from)] = cloud.files[inside]
		delete(cloud.files, inside)
	}
	for name, file := range moved {
		cloud.files[name] = file
	}
	cloud.touch(path.Dir(from))
	cloud.touch(path.Dir(to))
}

func (cloud *FakeNextcloud) inside(name string) (names []string) {
	for candidate := range cloud.files {
		if candidate == name || strings.HasPrefix(candidate, strings.TrimSuffix(name, "/")+"/") {
			names = append(names, candidate)
		}
	}
	return names
}

// Requests returns what was asked for since the last call.
func (cloud *FakeNextcloud) Requests() []string {
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	requests := cloud.requests
	cloud.requests = nil
	return requests
}

func (cloud *FakeNextcloud) find(request, name string) (*fakeFile, error) {
	cloud.requests = append(cloud.requests, request+" "+name)
	if cloud.Fault != nil {
		if err := cloud.Fault(request, name); err != nil {
			return nil, err
		}
	}
	file := cloud.files[name]
	if file == nil {
		return nil, nextcloud.ErrDAVNotFound
	}
	return file, nil
}

func (file *fakeFile) entry(name string) nextcloud.DAVEntry {
	entry := nextcloud.DAVEntry{Path: name, Name: path.Base(name), FileID: file.id, ETag: file.etag, IsCollection: file.folder}
	if !file.folder {
		length, modifiedAt := int64(len(file.content)), file.modifiedAt
		entry.ContentLength, entry.ModifiedAt = &length, &modifiedAt
	}
	return entry
}

func (cloud *FakeNextcloud) ListDAVDirectory(_ context.Context, _, _ string, _ []byte, directory string) ([]nextcloud.DAVEntry, error) {
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	folder, err := cloud.find("list", directory)
	if err != nil {
		return nil, err
	}
	entries := []nextcloud.DAVEntry{folder.entry(directory)}
	for name, file := range cloud.files {
		if name != "/" && path.Dir(name) == directory {
			entries = append(entries, file.entry(name))
		}
	}
	slices.SortFunc(entries[1:], func(a, b nextcloud.DAVEntry) int { return strings.Compare(a.Path, b.Path) })
	return entries, nil
}

func (cloud *FakeNextcloud) OpenDAVFile(_ context.Context, _, _ string, _ []byte, request nextcloud.DAVFileRequest) (nextcloud.DAVFileResponse, error) {
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	file, err := cloud.find("open", request.Path)
	if err != nil {
		return nextcloud.DAVFileResponse{}, err
	}
	if file.etag != request.ExpectedETag {
		return nextcloud.DAVFileResponse{}, nextcloud.ErrDAVPrecondition
	}
	length, modifiedAt := int64(len(file.content)), file.modifiedAt
	return nextcloud.DAVFileResponse{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(file.content)),
		ContentLength: length, TotalLength: length, ETag: file.etag, LastModified: &modifiedAt}, nil
}
