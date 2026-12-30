package imageformat

import "testing"

func TestRawDescriptorsAndCaseInsensitiveSuffixes(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name string
		want Format
		mime string
	}{
		{name: "Camera.NEF", want: FormatNEF, mime: "image/x-carlina-nef"},
		{name: "Camera.DnG", want: FormatDNG, mime: "image/x-carlina-dng"},
		{name: "Camera.Cr2", want: FormatCR2, mime: "image/x-carlina-cr2"},
		{name: "Camera.CR3", want: FormatCR3, mime: "image/x-carlina-cr3"},
		{name: "Camera.aRw", want: FormatARW, mime: "image/x-carlina-arw"},
		{name: "Camera.RAF", want: FormatRAF, mime: "image/x-carlina-raf"},
		{name: "Camera.OrF", want: FormatORF, mime: "image/x-carlina-orf"},
		{name: "Camera.rW2", want: FormatRW2, mime: "image/x-carlina-rw2"},
		{name: "Camera.raw", want: FormatRAW, mime: "image/x-carlina-raw"},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			descriptor, ok := FromFilename(test.name)
			if !ok || descriptor.Format != test.want || descriptor.MIME != test.mime || !descriptor.Raw ||
				descriptor.ResponseMIME != "application/octet-stream" {
				t.Fatalf("FromFilename(%q) = %+v, %t", test.name, descriptor, ok)
			}
		})
	}
}

func TestTIFFDescriptorCanonicalizesAliasesWithoutBecomingRAW(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name     string
		filename string
		media    string
	}{
		{name: "tif suffix", filename: "scan.TIF", media: "application/octet-stream"},
		{name: "tiff suffix", filename: "scan.tIfF", media: "application/octet-stream"},
		{name: "provider alias", filename: "scan.tiff", media: "image/x-tiff"},
		{name: "application alias", filename: "scan.tif", media: "application/tiff"},
		{name: "extensionless canonical", filename: "scan", media: "image/tiff"},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			descriptor, err := Resolve(test.filename, test.media)
			if err != nil || descriptor.Format != FormatTIFF || descriptor.MIME != "image/tiff" ||
				descriptor.Suffix != ".tif" || descriptor.Raw || descriptor.ResponseMIME != "image/tiff" {
				t.Fatalf("Resolve(%q, %q) = %+v, %v", test.filename, test.media, descriptor, err)
			}
		})
	}

	if IsCanonicalMediaType("image/x-tiff") || IsCanonicalMediaType("application/tiff") ||
		!IsCanonicalMediaType("image/tiff") {
		t.Fatal("TIFF alias persistence recognition is wrong")
	}
}

func TestResolveCanonicalizesAliasesAndRejectsMismatches(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name     string
		filename string
		media    string
		want     string
		wantErr  bool
	}{
		{name: "jpeg alias", filename: "photo.JPEG", media: "IMAGE/JPG", want: "image/jpeg"},
		{name: "tiff alias", filename: "scan.TIFF", media: "application/tiff", want: "image/tiff"},
		{name: "raw provider alias", filename: "photo.NEF", media: "image/x-nikon-nef", want: "image/x-carlina-nef"},
		{name: "raw as Linux names it", filename: "photo.raw", media: "image/x-panasonic-rw", want: "image/x-carlina-raw"},
		{name: "raw as Linux names it, with a different ending", filename: "photo.rw2", media: "image/x-panasonic-rw", wantErr: true},
		{name: "raw typed extensionless", filename: "camera", media: "image/x-canon-cr3", want: "image/x-carlina-cr3"},
		{name: "browser typed extensionless", filename: "photo", media: "image/jpeg", want: "image/jpeg"},
		{name: "generic suffix", filename: "photo.RAF", media: "application/octet-stream", want: "image/x-carlina-raf"},
		{name: "conflict", filename: "photo.jpg", media: "image/png", wantErr: true},
		{name: "unknown image", filename: "photo.jpg", media: "image/svg+xml", wantErr: true},
		{name: "generic raw hint", filename: "photo.dng", media: "image/x-dcraw", want: "image/x-carlina-dng"},
		{name: "generic raw hint for browser format", filename: "photo.jpg", media: "image/x-dcraw", wantErr: true},
		{name: "extensionless generic raw hint", filename: "photo", media: "image/x-dcraw", wantErr: true},
		{name: "dmg", filename: "installer.dmg", media: "image/jpeg", wantErr: true},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			descriptor, err := Resolve(test.filename, test.media)
			if test.wantErr {
				if err == nil {
					t.Fatal("Resolve() error = nil")
				}
				return
			}
			if err != nil || descriptor.MIME != test.want {
				t.Fatalf("Resolve() = %+v, %v; want %q", descriptor, err, test.want)
			}
		})
	}
}

func TestCanonicalMediaTypesDoNotTreatAliasesAsPersistedValues(t *testing.T) {
	t.Parallel()

	if !IsCanonicalMediaType("image/x-carlina-rw2") || IsCanonicalMediaType("image/x-panasonic-rw2") {
		t.Fatal("RAW persisted type recognition is not canonical")
	}
	supported := func(value string) bool { _, ok := FromMediaType(value); return ok }
	if !supported("image/x-panasonic-rw2") || !supported("application/tiff") || supported("image/x-dcraw") {
		t.Fatal("provider alias recognition is wrong")
	}
}
