//go:build linux

package source

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
)

// Both adapters run through the same bounded discovery/open contract. The
// provider-specific IDs differ, but callers get an inventory path, immutable
// pin, exact bytes, and a stale-pin failure with the same shape.
func TestBindingReaderContractDAVAndLocal(t *testing.T) {
	t.Parallel()
	const content = "reader contract bytes"
	size := int64(len(content))
	dav := &readerContractDAV{content: content, size: size}
	davReader := davBindingReader{client: dav, user: "user", login: "user", password: []byte("password")}
	assertBindingReaderExact(t, davReader, "/photo.jpg", content)

	root := t.TempDir()
	first := filepath.Join(root, "photo.jpg")
	if err := os.WriteFile(first, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	roots := localRootsForTest(t, root)
	defer roots.Close()
	localReader := localBindingReader{roots: roots, rootID: "photos", maximumFileBytes: 1 << 20}
	assertBindingReaderExact(t, localReader, "/photo.jpg", content)

	entries, _, err := localReader.List(context.Background(), "/")
	if err != nil || len(entries) != 1 {
		t.Fatalf("local List(before rename) = %+v, %v", entries, err)
	}
	externalID := entries[0].ExternalID
	if err := os.Rename(first, filepath.Join(root, "renamed.jpg")); err != nil {
		t.Fatal(err)
	}
	entries, _, err = localReader.List(context.Background(), "/")
	if err != nil || len(entries) != 1 || entries[0].ExternalID != externalID {
		t.Fatalf("local List(after rename) = %+v, %v; want stable identity %q", entries, err, externalID)
	}
	if err := os.WriteFile(filepath.Join(root, "renamed.jpg"), []byte(strings.Repeat("x", len(content))), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := localReader.Open(context.Background(), pinnedReadRequest{Method: http.MethodGet,
		Path: "/renamed.jpg", ExternalID: externalID, ExpectedETag: entries[0].ETag, ExpectedBytes: size}); err == nil || !errors.Is(err, ErrChanged) {
		t.Fatalf("local Open(stale pin) error = %v, want ErrChanged", err)
	}
	if _, _, err := localReader.List(context.Background(), "/../escape"); !errors.Is(err, ErrLocalPath) {
		t.Fatalf("local List(escape) error = %v, want ErrLocalPath", err)
	}
}

func TestDiscoveryFormatContractDAVAndLocal(t *testing.T) {
	t.Parallel()

	davEntries := []nextcloud.DAVEntry{
		{Path: "/Album", Name: "Album", FileID: "directory", IsCollection: true},
		{Path: "/Camera.NEF", Name: "Camera.NEF", FileID: "raw", MediaType: "image/x-dcraw"},
		{Path: "/Scan.TIFF", Name: "Scan.TIFF", FileID: "tiff", MediaType: "application/tiff"},
		{Path: "/installer.dmg", Name: "installer.dmg", FileID: "dmg", MediaType: "application/octet-stream"},
	}
	davDiscovered, davIgnored, err := convertDAVEntries(davEntries)
	if err != nil || davIgnored != 1 {
		t.Fatalf("convertDAVEntries() = %+v ignored=%d error=%v", davDiscovered, davIgnored, err)
	}

	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "Album"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Camera.NEF", "Scan.TIFF", "installer.dmg"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("source evidence"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	roots := localRootsForTest(t, root)
	defer roots.Close()
	localDiscovered, localIgnored, err := (localBindingReader{roots: roots, rootID: "photos", maximumFileBytes: 1 << 20}).List(t.Context(), "/")
	if err != nil || localIgnored != 1 {
		t.Fatalf("local List() = %+v ignored=%d error=%v", localDiscovered, localIgnored, err)
	}

	if got, want := discoveredFormatEvidence(davDiscovered), map[string]string{
		"Album": "", "Camera.NEF": "image/x-carlina-nef", "Scan.TIFF": "image/tiff",
	}; !maps.Equal(got, want) {
		t.Fatalf("DAV discovery = %#v, want %#v", got, want)
	}
	if got, want := discoveredFormatEvidence(localDiscovered), map[string]string{
		"Album": "", "Camera.NEF": "image/x-carlina-nef", "Scan.TIFF": "image/tiff",
	}; !maps.Equal(got, want) {
		t.Fatalf("local discovery = %#v, want %#v", got, want)
	}

	conflicting, ignored, err := convertDAVEntries([]nextcloud.DAVEntry{
		{Path: "/Album", Name: "Album", FileID: "directory", IsCollection: true},
		{Path: "/photo.jpg", Name: "photo.jpg", FileID: "conflict", MediaType: "image/x-nikon-nef"},
	})
	if err != nil || ignored != 1 || len(conflicting) != 1 || !conflicting[0].IsCollection {
		t.Fatalf("conflicting DAV descriptor = %+v ignored=%d error=%v", conflicting, ignored, err)
	}
}

func TestLocalRenameChangesCanonicalFormatEvidence(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	firstPath := filepath.Join(root, "camera.jpg")
	if err := os.WriteFile(firstPath, []byte("same source bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	roots := localRootsForTest(t, root)
	defer roots.Close()
	reader := localBindingReader{roots: roots, rootID: "photos", maximumFileBytes: 1 << 20}
	before, _, err := reader.List(t.Context(), "/")
	if err != nil || len(before) != 1 || before[0].MediaType != "image/jpeg" {
		t.Fatalf("List(before rename) = %+v, %v", before, err)
	}
	if err := os.Rename(firstPath, filepath.Join(root, "camera.NEF")); err != nil {
		t.Fatal(err)
	}
	after, _, err := reader.List(t.Context(), "/")
	if err != nil || len(after) != 1 || after[0].ExternalID != before[0].ExternalID ||
		after[0].MediaType != "image/x-carlina-nef" {
		t.Fatalf("List(after format rename) = %+v, %v", after, err)
	}
}

func discoveredFormatEvidence(entries []discoveredObject) map[string]string {
	result := make(map[string]string, len(entries))
	for _, entry := range entries {
		result[entry.Name] = entry.MediaType
	}
	return result
}

func assertBindingReaderExact(t *testing.T, reader bindingReader, path, content string) {
	t.Helper()
	entries, ignored, err := reader.List(context.Background(), "/")
	if err != nil || ignored != 0 || len(entries) != 1 || entries[0].ContentLength == nil {
		t.Fatalf("List() = %+v ignored=%d error=%v", entries, ignored, err)
	}
	entry := entries[0]
	response, err := reader.Open(context.Background(), pinnedReadRequest{Method: http.MethodGet, Path: path,
		ExternalID: entry.ExternalID, ExpectedETag: entry.ETag, ExpectedBytes: *entry.ContentLength})
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	bytes, readErr := io.ReadAll(response.Body)
	closeErr := response.Body.Close()
	wantDigest := sha256.Sum256([]byte(content))
	gotDigest := sha256.Sum256(bytes)
	if readErr != nil || closeErr != nil || string(bytes) != content || gotDigest != wantDigest ||
		response.ContentLength != int64(len(content)) {
		t.Fatalf("Open() bytes=%q read=%v close=%v response=%+v", bytes, readErr, closeErr, response)
	}
}

type readerContractDAV struct {
	content string
	size    int64
}

func (dav *readerContractDAV) ListDAVDirectory(context.Context, string, string, []byte, string) ([]nextcloud.DAVEntry, error) {
	return []nextcloud.DAVEntry{{Path: "/photo.jpg", Name: "photo.jpg", FileID: "fixed-file",
		ETag: `"dav-v1"`, MediaType: "image/jpeg", ContentLength: &dav.size}}, nil
}

func (dav *readerContractDAV) OpenDAVFile(_ context.Context, _, _ string, _ []byte,
	request nextcloud.DAVFileRequest,
) (nextcloud.DAVFileResponse, error) {
	if request.Path != "/photo.jpg" || request.ExpectedETag != `"dav-v1"` || request.ExpectedBytes != dav.size {
		return nextcloud.DAVFileResponse{}, ErrChanged
	}
	return nextcloud.DAVFileResponse{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(dav.content)),
		ContentLength: dav.size, TotalLength: dav.size, ETag: `"dav-v1"`}, nil
}
