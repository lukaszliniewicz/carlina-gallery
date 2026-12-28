package source

import (
	"context"
	"io"
	"time"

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
