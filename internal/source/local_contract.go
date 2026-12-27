package source

import (
	"context"
	"io"
	"net/http"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
)

// bindingReader is the provider-neutral source I/O seam. It deliberately
// accepts only a binding-scoped adapter constructed by the coordinator: paths
// are inventory paths, and a read always carries its discovered version pin.
// It is shared by DAV and local providers rather than being an interface-only
// local wrapper.
type bindingReader interface {
	List(context.Context, string) ([]discoveredObject, int, error)
	Open(context.Context, pinnedReadRequest) (pinnedReadResponse, error)
}

type pinnedReadRequest struct {
	Method        string
	Path          string
	ExpectedETag  string
	ExpectedBytes int64
	Range         string
	IfRange       string
	ExternalID    string
}

type pinnedReadResponse struct {
	Body          io.ReadCloser
	ExternalID    string
	ETag          string
	Bytes         int64
	StatusCode    int
	ContentLength int64
	TotalLength   int64
	ContentRange  string
	ModifiedAt    *time.Time
}

type davBindingReader struct {
	client   davClient
	user     string
	login    string
	password []byte
}

func (reader davBindingReader) List(ctx context.Context, directory string) ([]discoveredObject, int, error) {
	entries, err := reader.client.ListDAVDirectory(ctx, reader.user, reader.login, reader.password, directory)
	if err != nil {
		return nil, 0, err
	}
	discovered, ignored := convertDAVEntries(entries)
	return discovered, ignored, nil
}

func (reader davBindingReader) Open(ctx context.Context, request pinnedReadRequest) (pinnedReadResponse, error) {
	response, err := reader.client.OpenDAVFile(ctx, reader.user, reader.login, reader.password, nextcloud.DAVFileRequest{
		Method: request.Method, Path: request.Path, ExpectedETag: request.ExpectedETag,
		ExpectedBytes: request.ExpectedBytes, Range: request.Range, IfRange: request.IfRange,
	})
	if err != nil {
		return pinnedReadResponse{}, err
	}
	return pinnedReadResponse{Body: response.Body, ETag: response.ETag, StatusCode: response.StatusCode,
		ContentLength: response.ContentLength, TotalLength: response.TotalLength, ContentRange: response.ContentRange,
		ModifiedAt: response.LastModified}, nil
}

type localBindingReader struct {
	roots                        *LocalRoots
	rootID                       string
	selectedPath                 string
	selectedDirectoryFingerprint string
	// maximumFileBytes is what a listing reads; opening is bound by the pin.
	maximumFileBytes int64
}

func (reader localBindingReader) List(ctx context.Context, directory string) ([]discoveredObject, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	var entries []LocalEntry
	var err error
	if reader.selectedPath == "" {
		entries, err = reader.roots.ListContext(ctx, reader.rootID, directory, reader.maximumFileBytes)
	} else {
		entries, err = reader.roots.ListSelectedContext(ctx, reader.rootID, reader.selectedPath,
			reader.selectedDirectoryFingerprint, directory, reader.maximumFileBytes)
	}
	if err != nil {
		return nil, 0, err
	}
	result := make([]discoveredObject, 0, len(entries))
	ignored := 0
	for _, entry := range entries {
		mediaType := ""
		if !entry.IsCollection {
			descriptor, resolveErr := imageformat.Resolve(entry.Name, "")
			if resolveErr != nil {
				ignored++
				continue
			}
			mediaType = descriptor.MIME
		}
		var bytes *int64
		if !entry.IsCollection {
			size := entry.Size
			bytes = &size
		}
		modified := time.Unix(0, entry.ModifiedUnix).UTC()
		result = append(result, discoveredObject{ExternalID: entry.ExternalID, IdentityKind: "local_statx",
			Path: entry.Path, Name: entry.Name, IsCollection: entry.IsCollection, MediaType: mediaType,
			ETag: entry.ETag, ContentLength: bytes, ModifiedAt: &modified, TooLarge: entry.TooLarge})
	}
	return result, ignored, nil
}

func (reader localBindingReader) Open(ctx context.Context, request pinnedReadRequest) (pinnedReadResponse, error) {
	if err := ctx.Err(); err != nil {
		return pinnedReadResponse{}, err
	}
	body, entry, err := reader.roots.OpenContext(ctx, reader.rootID, request.Path, LocalFilePin{
		ExternalID: request.ExternalID, ETag: request.ExpectedETag, Size: request.ExpectedBytes,
	})
	if err != nil {
		return pinnedReadResponse{}, err
	}
	modified := time.Unix(0, entry.ModifiedUnix).UTC()
	return pinnedReadResponse{Body: &contextLocalReadCloser{ReadCloser: body, ctx: ctx},
		ExternalID: entry.ExternalID, ETag: entry.ETag, Bytes: entry.Size,
		StatusCode: http.StatusOK, ContentLength: entry.Size, TotalLength: entry.Size, ModifiedAt: &modified}, nil
}

type contextLocalReadCloser struct {
	io.ReadCloser
	ctx context.Context
}

func (reader *contextLocalReadCloser) Read(buffer []byte) (int, error) {
	if reader == nil || reader.ReadCloser == nil {
		return 0, ErrChanged
	}
	if err := reader.ctx.Err(); err != nil {
		return 0, err
	}
	return reader.ReadCloser.Read(buffer)
}

// localRootHandle is deliberately internal so host paths and descriptors do
// not escape the provider boundary. Platform implementations use it to keep a
// root pinned without ever accepting a path supplied by an API or job.
type localRootHandle interface {
	close() error
	list(canonicalPath string, maximumEntries int) ([]LocalEntry, error)
	listDirectories(canonicalPath string, maximumEntries int) ([]LocalEntry, error)
	openDirectory(canonicalPath string) (localRootHandle, localDirectoryIdentity, error)
	open(canonicalPath string, expected LocalFilePin) (io.ReadCloser, LocalEntry, error)
}

// localDirectoryIdentity is an adapter-private stable provenance token. It is
// transformed into a root-scoped digest before it leaves LocalRoots; raw Linux
// identity never reaches persistence, API responses, logs, or audit data.
type localDirectoryIdentity string
