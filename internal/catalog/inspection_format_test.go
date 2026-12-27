package catalog

import (
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
)

func TestResolveTargetSourceFormatNormalizesPersistedSourceFacts(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name      string
		filename  string
		mediaType string
		want      imageformat.Format
		wantErr   bool
	}{
		{name: "browser", filename: "photo.JPG", mediaType: "image/jpeg", want: imageformat.FormatJPEG},
		{name: "tiff", filename: "scan.tiff", mediaType: "image/tiff", want: imageformat.FormatTIFF},
		{name: "raw", filename: "camera.NEF", mediaType: "image/x-carlina-nef", want: imageformat.FormatNEF},
		{name: "generic provider hint is not persisted", filename: "camera.cr3", mediaType: "image/x-dcraw", wantErr: true},
		{name: "provider alias is not persisted", filename: "camera.nef", mediaType: "image/x-nikon-nef", wantErr: true},
		{name: "mismatched facts", filename: "camera.nef", mediaType: "image/jpeg", wantErr: true},
		{name: "unknown extension", filename: "installer.dmg", mediaType: "application/octet-stream", wantErr: true},
		{name: "unknown image MIME", filename: "photo.jpg", mediaType: "image/svg+xml", wantErr: true},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			got, err := resolveTargetSourceFormat(test.filename, test.mediaType)
			if test.wantErr {
				if err == nil {
					t.Fatal("resolveTargetSourceFormat() error = nil")
				}
				return
			}
			if err != nil || got != test.want {
				t.Fatalf("resolveTargetSourceFormat(%q, %q) = %v, %v; want %v", test.filename, test.mediaType, got, err, test.want)
			}
		})
	}
}
