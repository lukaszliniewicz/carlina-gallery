package searchmodel

import (
	"cmp"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/computer"
	"github.com/lukaszliniewicz/carlina-gallery/internal/safedial"
)

const (
	// publishedAt is a release that has the files, LICENSE and NOTICE, and nothing else.
	// scripts/make_search_model.py makes them. Another model needs a release of its own,
	// because every gallery with this version looks for these files here.
	publishedAt = "https://github.com/lukaszliniewicz/carlina-gallery/releases/download/search-model-1/"

	picturesFile = "siglip2-pictures.onnx"
	textsFile    = "siglip2-texts.onnx"

	// roomToSpare stays free on the disk, for the database and everything else.
	roomToSpare = 1 << 30
	// silence is how long a server may send nothing.
	silence = time.Minute
)

// File is one of the two files of the model.
type File struct {
	Name   string
	Bytes  int64
	SHA256 string
}

var published = []File{
	{picturesFile, 97_907_536, "cd94ee06366fcf086ad514dfdc152ee85eac7a4bca7d776a6e4432c3722b3723"},
	{textsFile, 286_208_674, "303a2ccf656ee570cbc6c81fdfc649f57c44e2771985dbbbfb156e5788a7a319"},
}

// Revision stands for the two files.
const Revision = "sha256:cd94ee06366fcf086ad514dfdc152ee85eac7a4bca7d776a6e4432c3722b3723+303a2ccf656ee570cbc6c81fdfc649f57c44e2771985dbbbfb156e5788a7a319"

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

func (problem Problem) Error() string { return "the model for search: " + string(problem) }

// ErrMissing means that the files are not all there, or not checked yet.
var ErrMissing = errors.New("the model for search is not there yet")

//go:embed tiny/*.onnx
var tinyModels embed.FS

// Files are the files of the model in a folder. The fields are for tests.
type Files struct {
	Directory string
	Address   string
	Files     []File
	Client    *http.Client
	// Try finds out whether the program works on this computer.
	Try func(context.Context) error

	mutex   sync.Mutex  // One look at the contents, or download, at a time.
	checked atomic.Bool // Whether the contents were right.
}

// NewFiles looks at nothing yet.
func NewFiles(directory string) *Files {
	return &Files{
		Directory: directory, Address: publishedAt, Files: published, Try: tryTinyModel,
		Client: &http.Client{
			Transport: &http.Transport{
				DialContext:       safedial.Dialer{Allowed: safedial.Public}.DialContext,
				ForceAttemptHTTP2: true, TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 30 * time.Second,
			},
			// GitHub sends everybody on to its file server.
			CheckRedirect: func(request *http.Request, via []*http.Request) error {
				if len(via) > 5 || request.URL.Scheme != "https" {
					return errors.New("the model for search is not where it should be")
				}
				return nil
			},
		},
	}
}

func tryTinyModel(ctx context.Context) error {
	model, err := tinyModels.ReadFile("tiny/pictures.onnx")
	if err != nil {
		return err
	}
	folder, err := os.MkdirTemp("", "search-model-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(folder) //nolint:errcheck
	file := filepath.Join(folder, "tiny.onnx")
	if err := os.WriteFile(file, model, 0o600); err != nil {
		return err
	}
	pictures := NewPictures(Program, file, 1)
	defer pictures.Close()
	_, err = ask(ctx, pictures.program, make([]byte, 3*pictureSide*pictureSide))
	return err
}

func (files *Files) path(file File) string { return filepath.Join(files.Directory, file.Name) }

// Sizes returns how large the files are, and how much of them is there.
func (files *Files) Sizes() (all, here int64) {
	for _, file := range files.Files {
		all += file.Bytes
		here += min(max(sizeOf(files.path(file)), sizeOf(files.path(file)+".part")), file.Bytes)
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
// them once, which takes a few seconds, and later looks only whether they still exist.
func (files *Files) Check() error {
	for _, file := range files.Files {
		if sizeOf(files.path(file)) != file.Bytes {
			files.checked.Store(false)
			return ErrMissing
		}
	}
	if files.checked.Load() {
		return nil
	}
	if !files.mutex.TryLock() {
		return ErrMissing // They are on their way, or somebody else reads them.
	}
	defer files.mutex.Unlock()
	for _, file := range files.Files {
		if !file.is(files.path(file)) {
			return ErrMissing
		}
	}
	files.checked.Store(true)
	return nil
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
	files.checked.Store(err == nil)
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
		if err := os.Rename(path, part); err != nil {
			return err
		}
	}
	for here := sizeOf(part); here < file.Bytes; {
		if disk, err := computer.Look(files.Directory); err == nil && disk.FreeDiskBytes < file.Bytes-here+roomToSpare {
			return NoRoom
		}
		err := files.download(ctx, file, part, here)
		before := here
		if here = sizeOf(part); here <= before || ctx.Err() != nil {
			return cmp.Or(err, error(NoConnection))
		}
	}
	if !file.is(part) {
		return errors.Join(Damaged, os.Remove(part))
	}
	return os.Rename(part, path)
}

// download adds to the part of a file that is here.
func (files *Files) download(ctx context.Context, file File, part string, here int64) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	silent := time.AfterFunc(silence, cancel)
	defer silent.Stop()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, files.Address+file.Name, nil)
	if err != nil {
		return err
	}
	request.Header.Set("User-Agent", "carlina-gallery")
	flags := os.O_CREATE | os.O_WRONLY | os.O_APPEND
	if here > 0 {
		request.Header.Set("Range", "bytes="+strconv.FormatInt(here, 10)+"-")
	}
	response, err := files.Client.Do(request)
	if err != nil {
		return fmt.Errorf("%w: %w", NoConnection, err)
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusPartialContent:
	case http.StatusOK: // The server begins again.
		flags, here = flags|os.O_TRUNC, 0
	default:
		return fmt.Errorf("%w: the server answers with %d", NoConnection, response.StatusCode)
	}
	target, err := os.OpenFile(part, flags, 0o600)
	if err != nil {
		return err
	}
	// One byte too many is enough to see that this is another file.
	source := &heard{io.LimitReader(response.Body, file.Bytes-here+1), silent}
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
	var failed error
	for _, file := range files.Files {
		for _, path := range []string{files.path(file), files.path(file) + ".part"} {
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				failed = errors.Join(failed, err)
			}
		}
	}
	return failed
}
