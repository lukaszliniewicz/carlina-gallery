// Package modelfiles gets the files of models that are too large for the image, or that not
// everybody may use, as soon as somebody wants them.
package modelfiles

import (
	"cmp"
	"compress/flate"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/computer"
	"github.com/lukaszliniewicz/carlina-gallery/internal/safedial"
)

const (
	// roomToSpare stays free on the disk, for the database and everything else.
	roomToSpare = 1 << 30
	// silence is how long a server may send nothing.
	silence = time.Minute
)

// File is one file of a model.
type File struct {
	Name   string
	Bytes  int64
	SHA256 string
	// In is set if the file is only published inside a ZIP file.
	In *Member
}

// Member is where a file is in a ZIP file, compressed with Deflate. The rest of the ZIP
// file is not fetched.
type Member struct {
	Name      string // of the ZIP file
	At, Bytes int64
}

// fetched is how many bytes are fetched for a file.
func (file File) fetched() int64 {
	if file.In != nil {
		return file.In.Bytes
	}
	return file.Bytes
}

// Problem is why the model could not be fetched, in the words of the API.
type Problem string

const (
	NoConnection Problem = "no_connection"
	NoRoom       Problem = "no_room"
	// Damaged means that a file is not the one that was published.
	Damaged Problem = "damaged"
	// NotPossible means that the program for the model does not run on this computer. It
	// is also the word for what should not happen, such as a folder that is read-only.
	NotPossible Problem = "not_possible"
)

func (problem Problem) Error() string { return "the files of a model: " + string(problem) }

// ErrMissing means that the files are not all there, or not checked yet.
var ErrMissing = errors.New("the files of the model are not there yet")

// Files are the files of a model in a folder. The fields are for tests.
type Files struct {
	Directory string
	Address   string
	Files     []File
	Client    *http.Client

	mutex   sync.Mutex  // One look at the contents, or download, at a time.
	checked atomic.Bool // Whether the contents were right.
}

// New looks at nothing yet. The address is that of the folder in which the files are.
func New(directory, address string, files ...File) *Files {
	return &Files{
		Directory: directory, Address: address, Files: files,
		Client: &http.Client{
			Transport: &http.Transport{
				DialContext:       safedial.Dialer{Allowed: safedial.Public}.DialContext,
				ForceAttemptHTTP2: true, TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 30 * time.Second,
			},
			// GitHub sends everybody on to its file server.
			CheckRedirect: func(request *http.Request, via []*http.Request) error {
				if len(via) > 5 || request.URL.Scheme != "https" {
					return errors.New("the files of the model are not where they should be")
				}
				return nil
			},
		},
	}
}

func (files *Files) path(file File) string { return filepath.Join(files.Directory, file.Name) }

// Sizes returns how much there is to fetch, and how much of it is there.
func (files *Files) Sizes() (all, here int64) {
	for _, file := range files.Files {
		all += file.fetched()
		if sizeOf(files.path(file)) == file.Bytes {
			here += file.fetched()
		} else {
			here += min(sizeOf(files.path(file)+".part"), file.fetched())
		}
	}
	return all, here
}

func sizeOf(path string) int64 {
	found, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return found.Size()
}

// Check returns ErrMissing unless all files are there and are the right ones. It reads
// them if nobody has done so, and later looks only whether they still exist. After a
// restart, it relies on the note from before, because on a slow disk it takes most of a
// minute to read them. Read makes sure of them then.
func (files *Files) Check() error {
	if files.complete() && (files.checked.Load() || files.noted()) {
		return nil
	}
	return files.Read()
}

// Read is like Check, but a note from before a restart is not enough for it.
func (files *Files) Read() error {
	if !files.complete() {
		files.checked.Store(false)
		return ErrMissing
	}
	if files.checked.Load() {
		return nil
	}
	if !files.mutex.TryLock() {
		return ErrMissing // They are on their way, or somebody else reads them.
	}
	defer files.mutex.Unlock()
	// As they are now. Somebody could put another file there in the meantime.
	note := files.note()
	for _, file := range files.Files {
		if !file.is(files.path(file)) {
			_ = os.Remove(files.notePath())
			return ErrMissing
		}
	}
	files.found(note)
	return nil
}

// complete says whether all files are there with the right size.
func (files *Files) complete() bool {
	return !slices.ContainsFunc(files.Files, func(file File) bool { return sizeOf(files.path(file)) != file.Bytes })
}

// note is a line for each file, with what changes when somebody writes to it.
func (files *Files) note() string {
	var note strings.Builder
	for _, file := range files.Files {
		found, err := os.Stat(files.path(file))
		if err != nil {
			return ""
		}
		fmt.Fprintln(&note, file.SHA256, found.Size(), found.ModTime().UnixNano(), file.Name)
	}
	return note.String()
}

// notePath is beside the files. Several models can be in one folder.
func (files *Files) notePath() string { return files.path(files.Files[0]) + ".checked" }

// noted says whether these files were right when somebody read them before a restart.
func (files *Files) noted() bool {
	before, err := os.ReadFile(files.notePath())
	return err == nil && len(before) > 0 && string(before) == files.note()
}

// found keeps in mind that the contents are right. Without the note, the next start has to
// read them before anybody can use them, and nothing else is lost.
func (files *Files) found(note string) {
	files.checked.Store(true)
	_ = os.WriteFile(files.notePath(), []byte(note), 0o600)
}

// is says whether a file has the right contents.
func (file File) is(path string) bool {
	opened, err := os.Open(path)
	if err != nil {
		return false
	}
	defer opened.Close()
	hash := sha256.New()
	_, err = io.Copy(hash, opened)
	return err == nil && hex.EncodeToString(hash.Sum(nil)) == file.SHA256
}

// Fetch gets what is missing of the files. The error wraps a Problem, unless the context
// has ended. What has come stays, and the next call goes on from there.
func (files *Files) Fetch(ctx context.Context) error {
	files.mutex.Lock()
	defer files.mutex.Unlock()
	files.checked.Store(false)
	err := os.MkdirAll(files.Directory, 0o700)
	for index := 0; err == nil && index < len(files.Files); index++ {
		err = files.fetch(ctx, files.Files[index])
	}
	var known Problem
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.Is(err, syscall.ENOSPC):
		return NoRoom
	case err != nil && !errors.As(err, &known):
		return fmt.Errorf("%w: %w", NotPossible, err)
	}
	if err == nil {
		files.found(files.note())
	}
	return err
}

func (files *Files) fetch(ctx context.Context, file File) error {
	path := files.path(file)
	part := path + ".part"
	if _, err := os.Stat(path); err == nil {
		if file.is(path) {
			return nil
		}
		// Somebody has put it there, and copying it may have been cut off.
		if file.In != nil {
			err = os.Remove(path)
		} else {
			err = os.Rename(path, part)
		}
		if err != nil {
			return err
		}
	}
	unpacked := int64(0)
	if file.In != nil {
		unpacked = file.Bytes
	}
	for here := sizeOf(part); here < file.fetched(); {
		if !files.haveRoom(file.fetched() - here + unpacked) {
			return NoRoom
		}
		err := files.download(ctx, file, part, here)
		before := here
		if here = sizeOf(part); here <= before || ctx.Err() != nil {
			return cmp.Or(err, error(NoConnection))
		}
	}
	if file.In != nil {
		// All of it may have come before a restart.
		if !files.haveRoom(unpacked) {
			return NoRoom
		}
		return file.unpack(part, path)
	}
	if !file.is(part) {
		return errors.Join(Damaged, os.Remove(part))
	}
	return os.Rename(part, path)
}

// haveRoom says whether that much fits on the disk. Where nobody knows, it does.
func (files *Files) haveRoom(bytes int64) bool {
	disk, err := computer.Look(files.Directory)
	return err != nil || disk.FreeDiskBytes >= bytes+roomToSpare
}

// unpack makes the file from the part of the ZIP file, which is gone then.
func (file File) unpack(part, path string) error {
	packed, err := os.Open(part)
	if err != nil {
		return err
	}
	defer packed.Close()
	unpacked := path + ".unpacked"
	target, err := os.OpenFile(unpacked, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	// One byte too many is enough to see that this is another file.
	_, err = io.Copy(target, io.LimitReader(flate.NewReader(packed), file.Bytes+1))
	err = errors.Join(err, target.Close())
	var written *fs.PathError
	switch {
	case errors.As(err, &written):
		return errors.Join(err, os.Remove(unpacked))
	case err != nil || !file.is(unpacked):
		return errors.Join(Damaged, os.Remove(unpacked), os.Remove(part))
	}
	return errors.Join(os.Rename(unpacked, path), os.Remove(part))
}

// download adds to the part of a file that is here.
func (files *Files) download(ctx context.Context, file File, part string, here int64) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	silent := time.AfterFunc(silence, cancel)
	defer silent.Stop()
	name, wanted := file.Name, ""
	if file.In != nil {
		name, wanted = file.In.Name, fmt.Sprintf("bytes=%d-%d", file.In.At+here, file.In.At+file.In.Bytes-1)
	} else if here > 0 {
		wanted = fmt.Sprintf("bytes=%d-", here)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, files.Address+name, nil)
	if err != nil {
		return err
	}
	request.Header.Set("User-Agent", "carlina-gallery")
	flags := os.O_CREATE | os.O_WRONLY | os.O_APPEND
	if wanted != "" {
		request.Header.Set("Range", wanted)
	}
	response, err := files.Client.Do(request)
	if err != nil {
		return fmt.Errorf("%w: %w", NoConnection, err)
	}
	defer response.Body.Close()
	switch {
	case response.StatusCode == http.StatusPartialContent:
	case response.StatusCode == http.StatusOK && file.In == nil: // The server begins again.
		flags, here = flags|os.O_TRUNC, 0
	default:
		return fmt.Errorf("%w: the server answers with %d", NoConnection, response.StatusCode)
	}
	target, err := os.OpenFile(part, flags, 0o600)
	if err != nil {
		return err
	}
	// One byte too many is enough to see that this is another file.
	source := &heard{io.LimitReader(response.Body, file.fetched()-here+1), silent}
	_, err = io.Copy(target, source)
	var written *fs.PathError
	switch err = errors.Join(err, target.Close()); {
	case errors.As(err, &written):
		return err
	case err != nil:
		return fmt.Errorf("%w: %w", NoConnection, err)
	}
	return nil
}

// heard puts off the end of a download as long as something comes.
type heard struct {
	io.Reader
	silent *time.Timer
}

func (reader *heard) Read(buffer []byte) (int, error) {
	count, err := reader.Reader.Read(buffer)
	if count > 0 {
		reader.silent.Reset(silence)
	}
	return count, err
}

// Remove deletes the files, and waits for a download that has just been stopped.
func (files *Files) Remove() error {
	files.mutex.Lock()
	defer files.mutex.Unlock()
	files.checked.Store(false)
	gone := []string{files.notePath()}
	for _, file := range files.Files {
		gone = append(gone, files.path(file), files.path(file)+".part", files.path(file)+".unpacked")
	}
	var failed error
	for _, path := range gone {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			failed = errors.Join(failed, err)
		}
	}
	return failed
}
