package source

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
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
	// Fault, if set, is asked before every request: "stat", "list" or "open", and
	// the path. It may change the files. For the other requests see
	// fake_nextcloud_changes_test.go.
	Fault func(request, path string) error
	// Answer, if set, has the last word about a request that changes something. do does
	// what was asked for, at once, later or never.
	Answer func(request, path string, do func() error) error
	// NoTrash is a server that deletes for good.
	NoTrash bool
	// LeaveOut, if set, says what is missing in a listing, although it is there.
	LeaveOut func(path string) bool
	// Unreadable, if set, says what is in a listing without what one has to know.
	Unreadable func(path string) bool
	// NoETag, if set, says which files have none in an answer.
	NoETag func(path string) bool
	// KeepETags is a server that does not notice changes.
	KeepETags bool

	mu       sync.Mutex
	files    map[string]*fakeFile
	trash    []fakeTrash
	lastID   int
	lastETag int
	requests []string
}

type fakeFile struct {
	id, etag   string
	folder     bool
	external   bool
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
	if cloud.KeepETags {
		if file := cloud.files[name]; file != nil && file.etag == "" {
			file.etag = `"never"`
		}
		return
	}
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

// Remove deletes something. The result takes it out of the trash again, and it is
// the same as before.
func (cloud *FakeNextcloud) Remove(name string) (restore func()) {
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	if cloud.delete(name) != nil {
		return func() {}
	}
	item := cloud.trash[len(cloud.trash)-1]
	return func() {
		cloud.mu.Lock()
		defer cloud.mu.Unlock()
		cloud.trash = slices.DeleteFunc(cloud.trash, func(other fakeTrash) bool { return other.name == item.name })
		cloud.put(name, item.files)
		cloud.touch(name)
	}
}

// Mount makes a folder the place of external storage.
func (cloud *FakeNextcloud) Mount(name string) {
	cloud.Mkdir(name)
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	cloud.files[name].external = true
}

func (cloud *FakeNextcloud) Move(from, to string) {
	cloud.Mkdir(path.Dir(to))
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

func (cloud *FakeNextcloud) ask(request, name string) error {
	cloud.requests = append(cloud.requests, request+" "+name)
	fault := cloud.Fault
	if fault == nil {
		return nil
	}
	cloud.mu.Unlock()
	defer cloud.mu.Lock()
	return fault(request, name)
}

func (cloud *FakeNextcloud) find(request, name string) (*fakeFile, error) {
	if err := cloud.ask(request, name); err != nil {
		return nil, err
	}
	file := cloud.files[name]
	if file == nil {
		return nil, nextcloud.ErrDAVNotFound
	}
	return file, nil
}

func (cloud *FakeNextcloud) entry(name string, file *fakeFile) nextcloud.DAVEntry {
	entry := nextcloud.DAVEntry{Path: name, Name: path.Base(name), FileID: file.id, ETag: file.etag, IsCollection: file.folder, Permissions: "RGDNV"}
	for above := name; above != "/"; above = path.Dir(above) {
		if folder := cloud.files[above]; folder != nil && folder.external {
			entry.MountType, entry.Permissions = "external", "MRGDNV"
		}
	}
	if cloud.NoETag != nil && cloud.NoETag(name) {
		entry.ETag = ""
	}
	if !file.folder {
		length, modifiedAt := int64(len(file.content)), file.modifiedAt
		entry.ContentLength, entry.ModifiedAt = &length, &modifiedAt
	}
	return entry
}

func (cloud *FakeNextcloud) StatDAVDirectory(ctx context.Context, user, login string, password []byte, directory string) (nextcloud.DAVEntry, error) {
	entry, err := cloud.StatDAVEntry(ctx, user, login, password, directory)
	if err == nil && !entry.IsCollection {
		return nextcloud.DAVEntry{}, nextcloud.ErrInvalidResponse
	}
	return entry, err
}

func (cloud *FakeNextcloud) StatDAVEntry(_ context.Context, _, _ string, _ []byte, name string) (nextcloud.DAVEntry, error) {
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	file, err := cloud.find("stat", name)
	if err != nil {
		return nextcloud.DAVEntry{}, err
	}
	return cloud.entry(name, file), nil
}

func (cloud *FakeNextcloud) StatDAVObject(_ context.Context, _, _ string, _ []byte, request nextcloud.DAVObjectStatRequest) (nextcloud.DAVObjectStat, error) {
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	file, err := cloud.find("stat", request.Path)
	if err != nil {
		return nextcloud.DAVObjectStat{}, err
	}
	modifiedAt := file.modifiedAt
	return nextcloud.DAVObjectStat{Path: request.Path, FileID: file.id, ETag: file.etag, Bytes: int64(len(file.content)),
		ModifiedAt: &modifiedAt, Permissions: cloud.entry(request.Path, file).Permissions}, nil
}

func (cloud *FakeNextcloud) ListDAVDirectory(_ context.Context, _, _ string, _ []byte, directory string) ([]nextcloud.DAVEntry, error) {
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	folder, err := cloud.find("list", directory)
	if err == nil && !folder.folder {
		err = nextcloud.ErrInvalidResponse
	}
	if err != nil {
		return nil, err
	}
	entries := []nextcloud.DAVEntry{cloud.entry(directory, folder)}
	for _, name := range slices.Sorted(maps.Keys(cloud.files)) {
		if name != "/" && path.Dir(name) == directory && (cloud.LeaveOut == nil || !cloud.LeaveOut(name)) {
			entry := cloud.entry(name, cloud.files[name])
			entry.Unreadable = cloud.Unreadable != nil && cloud.Unreadable(name)
			entries = append(entries, entry)
		}
	}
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
	response := nextcloud.DAVFileResponse{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(file.content)),
		ContentLength: length, TotalLength: length, ETag: file.etag, LastModified: &modifiedAt}
	var first, last int64
	if _, err := fmt.Sscanf(request.Range, "bytes=%d-%d", &first, &last); err == nil {
		response.StatusCode, response.ContentLength = http.StatusPartialContent, last-first+1
		response.ContentRange = fmt.Sprintf("bytes %d-%d/%d", first, last, length)
		response.Body = io.NopCloser(bytes.NewReader(file.content[first : last+1]))
	}
	return response, nil
}
