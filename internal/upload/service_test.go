package upload

import (
	"errors"
	"strings"
	"testing"
)

func TestNormalizeCreateManagedRequest(t *testing.T) {
	t.Parallel()

	const libraryID = "019c1234-5678-7abc-8def-0123456789ab"
	request, err := normalizeCreateManagedRequest(CreateManagedRequest{
		DestinationID:  " MANAGED_ORIGINALS:019C1234-5678-7ABC-8DEF-0123456789AB ",
		Filename:       " Cafe\u0301.JPG ",
		DeclaredMedia:  "IMAGE/JPEG",
		IdempotencyKey: " upload-1 ",
		RequestID:      " request-1 ",
	})
	if err != nil {
		t.Fatalf("normalizeCreateManagedRequest() error = %v", err)
	}
	if request.DestinationID != managedDestinationID(libraryID) || request.Filename != "Café.JPG" ||
		request.DeclaredMedia != "image/jpeg" || request.IdempotencyKey != "upload-1" || request.RequestID != "request-1" ||
		request.RelativeChild != "/" {
		t.Fatalf("normalized request = %+v", request)
	}
	tiff, err := normalizeCreateManagedRequest(CreateManagedRequest{
		DestinationID: managedDestinationID(libraryID), Filename: "scan.TIFF", DeclaredMedia: "application/tiff", IdempotencyKey: "upload-tiff",
	})
	if err != nil || tiff.DeclaredMedia != "image/tiff" {
		t.Fatalf("normalizeCreateManagedRequest(TIFF) = %+v, %v", tiff, err)
	}

	for _, invalid := range []CreateManagedRequest{
		{},
		{DestinationID: managedDestinationID(libraryID), Filename: "../photo.jpg", DeclaredMedia: "image/jpeg", IdempotencyKey: "a"},
		{DestinationID: managedDestinationID(libraryID), RelativeChild: "/folder", Filename: "photo.jpg", DeclaredMedia: "image/jpeg", IdempotencyKey: "a"},
		{DestinationID: nextcloudDestinationID(libraryID), Filename: "photo.jpg", DeclaredMedia: "image/jpeg", IdempotencyKey: "a"},
		{DestinationID: managedDestinationID(libraryID), Filename: "photo.jpg", DeclaredMedia: "text/plain", IdempotencyKey: "a"},
		{DestinationID: managedDestinationID(libraryID), Filename: "photo.jpg", DeclaredMedia: "image/jpeg", IdempotencyKey: strings.Repeat("x", maximumIdempotency+1)},
		{DestinationID: managedDestinationID(libraryID), Filename: "photo.jpg", DeclaredMedia: "image/jpeg", IdempotencyKey: "a\nb"},
	} {
		if _, err := normalizeCreateManagedRequest(invalid); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("normalizeCreateManagedRequest(%+v) error = %v, want ErrInvalidInput", invalid, err)
		}
	}
}

func TestNormalizeRelativeChild(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		input string
		want  string
	}{
		{"", "/"},
		{"/", "/"},
		{" /Album/Cafe\u0301/ ", "/Album/Café"},
	} {
		actual, err := normalizeRelativeChild(test.input)
		if err != nil || actual != test.want {
			t.Errorf("normalizeRelativeChild(%q) = %q, %v; want %q", test.input, actual, err, test.want)
		}
	}
	for _, invalid := range []string{"Album", "//Album", "/Album//Two", "/Album/../Two", "/Album\\Two", "/Album\x00Two"} {
		if _, err := normalizeRelativeChild(invalid); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("normalizeRelativeChild(%q) error = %v, want ErrInvalidInput", invalid, err)
		}
	}
}

func TestDestinationAndCatalogIDsAreStableAndOpaque(t *testing.T) {
	t.Parallel()

	const id = "019c1234-5678-7abc-8def-0123456789ab"
	if got := managedDestinationID(id); got != "managed_originals:"+id {
		t.Fatalf("managedDestinationID() = %q", got)
	}
	if got := nextcloudDestinationID(id); got != "nextcloud_dav:"+id {
		t.Fatalf("nextcloudDestinationID() = %q", got)
	}
	if got := catalogIdempotencyKey(id); got != "upload:"+id {
		t.Fatalf("catalogIdempotencyKey() = %q", got)
	}
}
