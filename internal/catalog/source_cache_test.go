package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

func TestSourceCacherRejectsContradictoryOrInvalidStreamsAndClosesThem(t *testing.T) {
	t.Parallel()

	store, err := storage.NewLocalStore("source-cache.test", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	request := SourceCacheRequest{
		MaterializationID: "00000000-0000-4000-8000-000000000001",
		SourceObjectID:    "00000000-0000-4000-8000-000000000002",
		AssetID:           "00000000-0000-4000-8000-000000000003",
		LibraryID:         "00000000-0000-4000-8000-000000000004",
		BackendKey:        store.BackendKey(),
		ETag:              `"version-1"`,
		Bytes:             2,
		MediaType:         "image/jxl",
		Filename:          "carlina.jxl",
	}
	lease := jobs.Lease{
		JobID: "00000000-0000-4000-8000-000000000005", WorkerID: "source-cache-test",
		Token: "00000000-0000-4000-8000-000000000006",
	}

	tests := []struct {
		name    string
		maximum int64
		mutate  func(*SourceCacheRequest)
		body    []byte
		want    error
	}{
		{name: "invalid signature", maximum: 100, body: []byte{1, 2}, want: ErrInvalidMedia},
		{name: "raw wrong signature", maximum: 100, mutate: func(value *SourceCacheRequest) {
			value.Filename, value.MediaType, value.Bytes = "camera.nef", "image/x-carlina-nef", 4
		}, body: []byte{0xff, 0xd8, 0xff, 0xd9}, want: ErrInvalidMedia},
		{name: "short body", maximum: 100, mutate: func(value *SourceCacheRequest) { value.Bytes = 3 },
			body: []byte{0xff, 0x0a}, want: ErrSourceVersionChanged},
		{name: "long body", maximum: 100, body: []byte{0xff, 0x0a, 1}, want: ErrSourceVersionChanged},
		{name: "policy limit", maximum: 1, body: []byte{0xff, 0x0a}, want: storage.ErrObjectTooLarge},
		{name: "store mismatch", maximum: 100, mutate: func(value *SourceCacheRequest) {
			value.BackendKey = "different.store"
		}, body: []byte{0xff, 0x0a}, want: ErrStoreMismatch},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			value := request
			if test.mutate != nil {
				test.mutate(&value)
			}
			body := &sourceCacheTestBody{Reader: bytes.NewReader(test.body)}
			cacher, err := NewSourceCacher(&Repository{}, store, test.maximum)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := cacher.Cache(context.Background(), lease, value, body); !errors.Is(err, test.want) {
				t.Fatalf("Cache() error = %v, want %v", err, test.want)
			}
			if !body.closed {
				t.Fatal("Cache() did not close its source stream")
			}
		})
	}
}

func TestNormalizeSourceCacheAllowsNextcloudLengthBasenames(t *testing.T) {
	t.Parallel()

	filename := strings.Repeat("c", 300) + ".jxl"
	request, err := normalizeSourceCacheRequest(SourceCacheRequest{
		MaterializationID: "00000000-0000-4000-8000-000000000001",
		SourceObjectID:    "00000000-0000-4000-8000-000000000002",
		AssetID:           "00000000-0000-4000-8000-000000000003",
		LibraryID:         "00000000-0000-4000-8000-000000000004",
		BackendKey:        "source.cache",
		ETag:              `"version-1"`,
		Bytes:             2,
		MediaType:         "image/jxl",
		Filename:          filename,
	})
	if err != nil || request.Filename != filename {
		t.Fatalf("normalizeSourceCacheRequest() filename length = %d, error = %v", len([]rune(request.Filename)), err)
	}
}

func TestNormalizeSourceCacheCanonicalizesAndRejectsFormatConflicts(t *testing.T) {
	t.Parallel()

	request := SourceCacheRequest{
		MaterializationID: "00000000-0000-4000-8000-000000000001",
		SourceObjectID:    "00000000-0000-4000-8000-000000000002",
		AssetID:           "00000000-0000-4000-8000-000000000003",
		LibraryID:         "00000000-0000-4000-8000-000000000004",
		BackendKey:        "source.cache", ETag: `"version-1"`, Bytes: 2,
		Filename: "Camera.RAF", MediaType: "image/x-dcraw",
	}
	normalized, err := normalizeSourceCacheRequest(request)
	if err != nil || normalized.MediaType != "image/x-carlina-raf" {
		t.Fatalf("normalizeSourceCacheRequest() = %+v, %v", normalized, err)
	}
	request.Filename, request.MediaType = "scan.TIFF", "application/tiff"
	normalized, err = normalizeSourceCacheRequest(request)
	if err != nil || normalized.MediaType != "image/tiff" {
		t.Fatalf("normalizeSourceCacheRequest(TIFF) = %+v, %v", normalized, err)
	}
	request.Filename, request.MediaType = "Camera.jpg", "image/x-nikon-nef"
	if _, err := normalizeSourceCacheRequest(request); err == nil {
		t.Fatal("normalizeSourceCacheRequest(conflicting MIME and suffix) error = nil")
	}
}

func TestNormalizeSourceCacheCopiesSourceModifiedSnapshot(t *testing.T) {
	t.Parallel()

	modifiedAt := time.Date(2024, time.February, 29, 23, 59, 59, 123_000_000, time.FixedZone("source", 2*60*60))
	normalized, err := normalizeSourceCacheRequest(SourceCacheRequest{
		MaterializationID: "00000000-0000-4000-8000-000000000001",
		SourceObjectID:    "00000000-0000-4000-8000-000000000002",
		AssetID:           "00000000-0000-4000-8000-000000000003",
		LibraryID:         "00000000-0000-4000-8000-000000000004",
		BackendKey:        "source.cache", ETag: `"version-1"`, Bytes: 2,
		Filename: "Camera.jpg", MediaType: "image/jpeg", SourceModifiedAt: &modifiedAt,
	})
	if err != nil || normalized.SourceModifiedAt == nil || normalized.SourceModifiedAt == &modifiedAt ||
		!normalized.SourceModifiedAt.Equal(modifiedAt.UTC()) || normalized.SourceModifiedAt.Location() != time.UTC {
		t.Fatalf("normalizeSourceCacheRequest() source modified = %+v, %v", normalized.SourceModifiedAt, err)
	}
}

func TestNormalizeSourceCachePreservesOpaquePublicationWithoutSerializingIt(t *testing.T) {
	t.Parallel()

	publication := &sourceCacheUnitPublication{}
	normalized, err := normalizeSourceCacheRequest(SourceCacheRequest{
		MaterializationID: "00000000-0000-4000-8000-000000000001",
		SourceObjectID:    "00000000-0000-4000-8000-000000000002",
		AssetID:           "00000000-0000-4000-8000-000000000003",
		LibraryID:         "00000000-0000-4000-8000-000000000004",
		BackendKey:        "source.cache", ETag: `"version-1"`, Bytes: 2,
		Filename: "Camera.jpg", MediaType: "image/jpeg", Publication: publication,
	})
	if err != nil {
		t.Fatal(err)
	}
	if normalized.Publication != publication {
		t.Fatalf("normalizeSourceCacheRequest() publication = %#v, want exact opaque capability", normalized.Publication)
	}
	document, err := json.Marshal(normalized)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(document, []byte("Publication")) || bytes.Contains(document, []byte("publication")) {
		t.Fatalf("SourceCacheRequest JSON exposed publication: %s", document)
	}
}

type sourceCacheUnitPublication struct{}

func (*sourceCacheUnitPublication) Publish(context.Context, pgx.Tx) error { return nil }

type sourceCacheTestBody struct {
	io.Reader
	closed bool
}

func (body *sourceCacheTestBody) Close() error {
	body.closed = true
	return nil
}
