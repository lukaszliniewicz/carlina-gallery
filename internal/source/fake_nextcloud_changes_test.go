package source

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"path"
	"slices"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
)

// The requests that change something in a FakeNextcloud, "move", "make", "delete" and
// "restore", and those about its trash, "trash", "keeps", and "search" for an ID. The
// answers are those of Nextcloud 33.

// fakeTrash is something that somebody has deleted, with everything in it by the paths
// below it.
type fakeTrash struct {
	name, from string
	files      map[string]*fakeFile
}

func (cloud *FakeNextcloud) change(request, name string, do func() error) error {
	cloud.mu.Lock()
	answer, err := cloud.Answer, cloud.ask(request, name)
	cloud.mu.Unlock()
	if err != nil {
		return err
	}
	locked := func() error {
		cloud.mu.Lock()
		defer cloud.mu.Unlock()
		return do()
	}
	if answer == nil {
		return locked()
	}
	return answer(request, name, locked)
}

// take removes something with everything in it, which it returns by the paths below it.
func (cloud *FakeNextcloud) take(name string) map[string]*fakeFile {
	taken := map[string]*fakeFile{}
	for _, inside := range cloud.inside(name) {
		taken[strings.TrimPrefix(inside, name)] = cloud.files[inside]
		delete(cloud.files, inside)
	}
	cloud.touch(path.Dir(name))
	return taken
}

func (cloud *FakeNextcloud) put(name string, files map[string]*fakeFile) {
	for below, file := range files {
		cloud.files[name+below] = file
	}
	cloud.touch(path.Dir(name))
}

func (cloud *FakeNextcloud) MoveDAVEntry(_ context.Context, _, _ string, _ []byte, move nextcloud.DAVMoveRequest) error {
	return cloud.change("move", move.From, func() error {
		file, above := cloud.files[move.From], cloud.files[path.Dir(move.To)]
		switch {
		case file == nil && move.ExpectedETag == "":
			return nextcloud.ErrDAVNotFound
		case file == nil, move.ExpectedETag != "" && move.ExpectedETag != file.etag, cloud.files[move.To] != nil:
			return nextcloud.ErrDAVPrecondition
		case above == nil || !above.folder:
			return &nextcloud.DAVRemoteError{Operation: "MOVE", StatusCode: http.StatusConflict}
		}
		cloud.put(move.To, cloud.take(move.From))
		return nil
	})
}

func (cloud *FakeNextcloud) MakeDAVDirectory(_ context.Context, _, _ string, _ []byte, directory string) error {
	return cloud.change("make", directory, func() error {
		status := 0
		if cloud.files[directory] != nil {
			status = http.StatusMethodNotAllowed
		} else if above := cloud.files[path.Dir(directory)]; above == nil || !above.folder {
			status = http.StatusConflict
		}
		if status != 0 {
			return &nextcloud.DAVRemoteError{Operation: "MKCOL", StatusCode: status}
		}
		cloud.add(directory, &fakeFile{folder: true})
		return nil
	})
}

func (cloud *FakeNextcloud) KeepsDeletedFiles(context.Context, string, []byte) (bool, error) {
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	return !cloud.NoTrash, cloud.ask("keeps", "")
}

func (cloud *FakeNextcloud) DeleteDAVDirectory(_ context.Context, _, _ string, _ []byte, directory string) error {
	return cloud.change("delete", directory, func() error { return cloud.delete(directory) })
}

func (cloud *FakeNextcloud) DeleteDAVObject(_ context.Context, _, _ string, _ []byte, request nextcloud.DAVDeleteRequest) error {
	return cloud.change("delete", request.Path, func() error {
		if file := cloud.files[request.Path]; file == nil || file.etag != request.ExpectedETag {
			return nextcloud.ErrDAVPrecondition
		}
		return cloud.delete(request.Path)
	})
}

func (cloud *FakeNextcloud) delete(name string) error {
	if cloud.files[name] == nil {
		return nextcloud.ErrDAVNotFound
	}
	files := cloud.take(name)
	if cloud.NoTrash {
		return nil
	}
	cloud.lastETag++
	cloud.trash = append(cloud.trash, fakeTrash{fmt.Sprintf("%s.d%d", path.Base(name), cloud.lastETag), name, files})
	return nil
}

func (cloud *FakeNextcloud) ListDAVTrash(context.Context, string, string, []byte) (entries []nextcloud.DAVTrashEntry, err error) {
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	if err := cloud.ask("trash", ""); err != nil {
		return nil, err
	}
	for _, item := range cloud.trash {
		entries = append(entries, nextcloud.DAVTrashEntry{Href: "/" + item.name, FileID: item.files[""].id, Filename: path.Base(item.from), OriginalLocation: item.from})
	}
	return entries, nil
}

// inTrash finds the item with a path, and what is below it.
func (cloud *FakeNextcloud) inTrash(href string) (index int, below string) {
	name, below, _ := strings.Cut(strings.TrimPrefix(href, "/"), "/")
	index = slices.IndexFunc(cloud.trash, func(item fakeTrash) bool { return item.name == name })
	if index < 0 || below == "" {
		return index, ""
	}
	if below = "/" + below; cloud.trash[index].files[below] == nil {
		return -1, ""
	}
	return index, below
}

func (cloud *FakeNextcloud) ListDAVTrashDirectory(_ context.Context, _, _ string, _ []byte, href string) ([]nextcloud.DAVEntry, error) {
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	if err := cloud.ask("trash", href); err != nil {
		return nil, err
	}
	index, folder := cloud.inTrash(href)
	if index < 0 {
		return nil, nextcloud.ErrDAVNotFound
	}
	item := cloud.trash[index]
	var entries []nextcloud.DAVEntry
	for _, below := range slices.Sorted(maps.Keys(item.files)) {
		if below == folder || below != "" && strings.TrimSuffix(path.Dir(below), "/") == folder {
			entry := cloud.entry("/"+item.name+below, item.files[below])
			entry.ETag = `"when it was deleted"`
			if below != folder && cloud.Unreadable != nil && cloud.Unreadable(entry.Path) {
				entry.Unreadable, entry.IsCollection = true, false
			}
			entries = append(entries, entry)
		}
	}
	return entries, nil
}

// RestoreDAVTrashObject chooses the place like a real server.
func (cloud *FakeNextcloud) RestoreDAVTrashObject(_ context.Context, _, _ string, _ []byte, entry nextcloud.DAVTrashEntry) error {
	return cloud.change("restore", entry.Href, func() error {
		index, below := cloud.inTrash(entry.Href)
		if index < 0 {
			return nextcloud.ErrDAVNotFound
		}
		item, files := cloud.trash[index], map[string]*fakeFile{}
		place := item.from
		if below != "" {
			place = "/" + path.Base(below)
		}
		for name, file := range item.files {
			if rest, inside := strings.CutPrefix(name, below); inside && (rest == "" || rest[0] == '/') {
				files[rest] = file
				delete(item.files, name)
			}
		}
		if below == "" {
			cloud.trash = slices.Delete(cloud.trash, index, index+1)
		}
		if cloud.files[path.Dir(place)] == nil {
			place = "/" + path.Base(place)
		}
		for ending := path.Ext(place); cloud.files[place] != nil; {
			place = strings.TrimSuffix(place, ending) + " (restored)" + ending
		}
		cloud.put(place, files)
		if files[""].folder {
			cloud.touch(place)
		}
		return nil
	})
}

func (cloud *FakeNextcloud) FindDAVEntry(_ context.Context, _, _ string, _ []byte, fileID string) (nextcloud.DAVEntry, error) {
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	if err := cloud.ask("search", fileID); err != nil {
		return nextcloud.DAVEntry{}, err
	}
	for name, file := range cloud.files {
		if file.id == fileID {
			return cloud.entry(name, file), nil
		}
	}
	return nextcloud.DAVEntry{}, nextcloud.ErrDAVNotFound
}

// Rename moves something as nobody else sees it. A place in the trash is one that the
// gallery gives a folder.
func (cloud *FakeNextcloud) Rename(from, to string) {
	fromID, _, isInTrash := inCloudTrash(from)
	_, _, goesToTrash := inCloudTrash(to)
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	switch {
	case goesToTrash:
		_ = cloud.delete(from)
	case isInTrash:
		index := slices.IndexFunc(cloud.trash, func(item fakeTrash) bool { return item.files[""].id == fromID })
		cloud.put(to, cloud.trash[index].files)
		cloud.trash = slices.Delete(cloud.trash, index, index+1)
	default:
		cloud.put(to, cloud.take(from))
	}
}

// ContentOf gives the files below a folder by their paths there. What was there before
// somebody has deleted it is below the trash.
func (cloud *FakeNextcloud) ContentOf(folder, trash string) map[string]string {
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	content := map[string]string{}
	for _, name := range cloud.inside(folder) {
		if file := cloud.files[name]; !file.folder {
			content[strings.TrimPrefix(name, folder+"/")] = string(file.content)
		}
	}
	for _, item := range cloud.trash {
		for below, file := range item.files {
			if place, inside := strings.CutPrefix(item.from+below, folder+"/"); inside && !file.folder {
				content[trash+place] = string(file.content)
			}
		}
	}
	return content
}

// EmptyTrash deletes everything in the trash for good.
func (cloud *FakeNextcloud) EmptyTrash() {
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	cloud.trash = nil
}
