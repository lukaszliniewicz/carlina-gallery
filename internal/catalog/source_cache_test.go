package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestNormalizeSourceCacheAllowsNextcloudLengthBasenames(t *testing.T) {
	t.Parallel()

	filename := strings.Repeat("c", 300) + ".jxl"
	request, err := normalizeSourceCacheRequest(SourceCacheRequest{
		MaterializationID: "00000000-0000-4000-8000-000000000001",
		SourceObjectID:    "00000000-0000-4000-8000-000000000002",
		AssetID:           "00000000-0000-4000-8000-000000000003",
		LibraryID:         "00000000-0000-4000-8000-000000000004",
		BackendKey:        "source.cache",
		Version:           "version-1",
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
		BackendKey:        "source.cache", Version: "version-1", Bytes: 2,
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

func TestNormalizeSourceCachePreservesOpaquePublicationWithoutSerializingIt(t *testing.T) {
	t.Parallel()

	publication := &sourceCacheUnitPublication{}
	normalized, err := normalizeSourceCacheRequest(SourceCacheRequest{
		MaterializationID: "00000000-0000-4000-8000-000000000001",
		SourceObjectID:    "00000000-0000-4000-8000-000000000002",
		AssetID:           "00000000-0000-4000-8000-000000000003",
		LibraryID:         "00000000-0000-4000-8000-000000000004",
		BackendKey:        "source.cache", Version: "version-1", Bytes: 2,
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
