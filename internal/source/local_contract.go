package source

import (
	"context"
	"io"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
)

type pinnedReadRequest struct {
	Method        string
	Path          string
	ExpectedETag  string
	ExpectedBytes int64
	Range         string
	IfRange       string
}

type pinnedReadResponse struct {
	Body          io.ReadCloser
	ETag          string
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

// localObjects turns the entries of a folder into objects of the inventory. It
// leaves out what is no photo, and counts it.
func localObjects(entries []LocalEntry, largest int64) ([]discoveredObject, int) {
	objects := make([]discoveredObject, 0, len(entries))
	ignored := 0
	for _, entry := range entries {
		object := discoveredObject{ExternalID: entry.ExternalID, IdentityKind: "local_statx", Path: entry.Path, Name: entry.Name,
			IsCollection: entry.IsCollection, ETag: entry.ETag, ModifiedAt: &entry.ModifiedAt}
		if !entry.IsCollection {
			descriptor, err := imageformat.Resolve(entry.Name, "")
			if err != nil {
				ignored++
				continue
			}
			object.MediaType, object.ContentLength, object.TooLarge = descriptor.MIME, &entry.Size, entry.Size > largest
		}
		objects = append(objects, object)
	}
	return objects, ignored
}
