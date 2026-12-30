package catalog

import (
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
)

func TestNormalizeUploadRequest(t *testing.T) {
	t.Parallel()

	request, err := normalizeUploadRequest(UploadRequest{
		LibraryID:      "019C1234-5678-7ABC-8DEF-0123456789AB",
		IdempotencyKey: " upload-1 ",
		Filename:       " flower.jpg ",
		MediaType:      "IMAGE/JPEG",
	})
	if err != nil {
		t.Fatalf("normalizeUploadRequest() error = %v", err)
	}
	if request.LibraryID != "019c1234-5678-7abc-8def-0123456789ab" ||
		request.IdempotencyKey != "upload-1" || request.Filename != "flower.jpg" || request.MediaType != "image/jpeg" {
		t.Fatalf("normalized request = %+v", request)
	}
	for _, test := range []struct {
		name     string
		filename string
		media    string
		want     string
	}{
		{name: "provider raw alias", filename: "camera.NEF", media: "image/x-nikon-nef", want: "image/x-carlina-nef"},
		{name: "nextcloud raw hint", filename: "camera.rw2", media: "image/x-dcraw", want: "image/x-carlina-rw2"},
		{name: "tiff provider alias", filename: "scan.TIFF", media: "application/tiff", want: "image/tiff"},
		{name: "extensionless browser", filename: "camera", media: "image/jpeg", want: "image/jpeg"},
		{name: "extensionless raw", filename: "camera", media: "image/x-canon-cr3", want: "image/x-carlina-cr3"},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			value, normalizeErr := normalizeUploadRequest(UploadRequest{
				LibraryID: request.LibraryID, IdempotencyKey: "key", Filename: test.filename, MediaType: test.media,
			})
			if normalizeErr != nil || value.MediaType != test.want {
				t.Fatalf("normalizeUploadRequest() = %+v, %v; want %q", value, normalizeErr, test.want)
			}
		})
	}

	tests := []UploadRequest{
		{},
		{LibraryID: request.LibraryID, IdempotencyKey: "key", Filename: "../photo.jpg", MediaType: "image/jpeg"},
		{LibraryID: request.LibraryID, IdempotencyKey: "key", Filename: "photo.jpg", MediaType: "text/plain"},
		{LibraryID: request.LibraryID, IdempotencyKey: "key", Filename: "photo.jpg", MediaType: "image/png"},
		{LibraryID: request.LibraryID, IdempotencyKey: "key", Filename: "installer.dmg", MediaType: "image/jpeg"},
		{LibraryID: request.LibraryID, IdempotencyKey: "key", Filename: "camera", MediaType: "image/x-dcraw"},
		{LibraryID: request.LibraryID, IdempotencyKey: strings.Repeat("x", 513), Filename: "photo.jpg", MediaType: "image/jpeg"},
	}
	for index, invalid := range tests {
		if _, err := normalizeUploadRequest(invalid); err == nil {
			t.Errorf("normalizeUploadRequest(invalid %d) error = nil", index)
		}
	}
}

func TestValidateMediaHeader(t *testing.T) {
	t.Parallel()

	tests := []struct {
		format imageformat.Format
		header []byte
	}{
		{imageformat.FormatJPEG, []byte{0xff, 0xd8, 0xff, 0xd9}},
		{imageformat.FormatPNG, []byte{137, 'P', 'N', 'G', 13, 10, 26, 10}},
		{imageformat.FormatTIFF, []byte{'I', 'I', 42, 0}},
		{imageformat.FormatTIFF, []byte{'M', 'M', 0, 43, 0, 8, 0, 0}},
		{imageformat.FormatWebP, []byte{'R', 'I', 'F', 'F', 4, 0, 0, 0, 'W', 'E', 'B', 'P'}},
		{imageformat.FormatJXL, []byte{0xff, 0x0a}},
		{imageformat.FormatJXL, []byte{0, 0, 0, 12, 'J', 'X', 'L', ' ', 13, 10, 0x87, 10}},
		{imageformat.FormatAVIF, []byte{0, 0, 0, 16, 'f', 't', 'y', 'p', 'a', 'v', 'i', 'f', 0, 0, 0, 0}},
		{imageformat.FormatHEIC, []byte{0, 0, 0, 16, 'f', 't', 'y', 'p', 'h', 'e', 'i', 'c', 0, 0, 0, 0}},
		{imageformat.FormatHEIF, []byte{0, 0, 0, 16, 'f', 't', 'y', 'p', 'm', 'i', 'f', '1', 0, 0, 0, 0}},
		{imageformat.FormatNEF, []byte{'I', 'I', 42, 0}},
		{imageformat.FormatDNG, []byte{'M', 'M', 0, 42}},
		{imageformat.FormatDNG, []byte{'I', 'I', 43, 0, 8, 0, 0, 0}},
		{imageformat.FormatARW, []byte{'I', 'I', 42, 0}},
		{imageformat.FormatCR2, []byte{'I', 'I', 42, 0, 0, 0, 0, 0, 'C', 'R', 2, 0}},
		{imageformat.FormatCR3, []byte{0, 0, 0, 16, 'f', 't', 'y', 'p', 'c', 'r', 'x', ' ', 0, 0, 0, 0}},
		{imageformat.FormatRAF, []byte("FUJIFILMCCD-RAW ")},
		{imageformat.FormatORF, []byte{'I', 'I', 'R', 'O'}},
		{imageformat.FormatORF, []byte{'M', 'M', 'O', 'R'}},
		{imageformat.FormatRW2, []byte{'I', 'I', 'U', 0}},
		{imageformat.FormatRAW, []byte{'I', 'I', 'U', 0}},
		{imageformat.FormatRAW, []byte{'M', 'M', 0, 42}},
	}
	for _, test := range tests {
		if err := validateMediaHeader(test.format, test.header); err != nil {
			t.Errorf("validateMediaHeader(%d) error = %v", test.format, err)
		}
	}
	for _, test := range []struct {
		format imageformat.Format
		header []byte
	}{
		{imageformat.FormatJPEG, []byte("not jpeg")},
		{imageformat.FormatNEF, []byte{'M', 'M', 0, 43}},
		{imageformat.FormatCR2, []byte{'I', 'I', 42, 0}},
		{imageformat.FormatRAF, []byte("not-fujifilm")},
		{imageformat.FormatORF, []byte{'I', 'I', 42, 0}},
		{imageformat.FormatRW2, []byte{'I', 'I', 42, 0}},
		{imageformat.FormatRAW, []byte("any other data")},
	} {
		if err := validateMediaHeader(test.format, test.header); err != nil {
			continue
		}
		t.Errorf("validateMediaHeader(%d) accepted malformed header", test.format)
	}
	if err := validateMediaHeader(imageformat.FormatJPEG, []byte("not jpeg")); err == nil {
		t.Fatal("validateMediaHeader(mismatch) error = nil")
	}
}

func TestIngestJobKeyIsBoundedAndStable(t *testing.T) {
	t.Parallel()

	first := ingestJobKey("019c1234-5678-7abc-8def-0123456789ab", strings.Repeat("x", 512))
	second := ingestJobKey("019c1234-5678-7abc-8def-0123456789ab", strings.Repeat("x", 512))
	if first != second || len(first) > 100 || !strings.HasPrefix(first, "catalog.ingest:") {
		t.Fatalf("ingestJobKey() = %q", first)
	}
	if first == ingestJobKey("019c1234-5678-7abc-8def-0123456789ac", strings.Repeat("x", 512)) {
		t.Fatal("ingestJobKey() is not scoped to a library")
	}
}
