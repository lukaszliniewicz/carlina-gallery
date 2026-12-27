package imageformat

import "testing"

func TestValidateHeaderIsReusableAtUploadBoundaries(t *testing.T) {
	t.Parallel()

	if err := ValidateHeader(FormatJPEG, []byte{0xff, 0xd8, 0xff, 0xdb}); err != nil {
		t.Fatalf("ValidateHeader(JPEG) error = %v", err)
	}
	if err := ValidateHeader(FormatPNG, []byte{0xff, 0xd8, 0xff, 0xdb}); err == nil {
		t.Fatal("ValidateHeader(PNG with JPEG bytes) error = nil")
	}
}

func TestValidateHeaderRecognizesClassicAndBigTIFFWithoutConflatingRAWFormats(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name   string
		header []byte
	}{
		{name: "classic little endian", header: []byte{'I', 'I', 42, 0, 8, 0, 0, 0}},
		{name: "classic big endian", header: []byte{'M', 'M', 0, 42, 0, 0, 0, 8}},
		{name: "big little endian", header: []byte{'I', 'I', 43, 0, 8, 0, 0, 0}},
		{name: "big big endian", header: []byte{'M', 'M', 0, 43, 0, 8, 0, 0}},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if err := ValidateHeader(FormatTIFF, test.header); err != nil {
				t.Fatalf("ValidateHeader(TIFF) error = %v", err)
			}
		})
	}

	if err := ValidateHeader(FormatTIFF, []byte{'I', 'I', 42}); err == nil {
		t.Fatal("ValidateHeader(TIFF truncated) error = nil")
	}
	if err := ValidateHeader(FormatTIFF, []byte{0xff, 0xd8, 0xff, 0xdb}); err == nil {
		t.Fatal("ValidateHeader(TIFF with JPEG bytes) error = nil")
	}
	if err := ValidateHeader(FormatNEF, []byte{'M', 'M', 0, 42, 0, 0, 0, 8}); err != nil {
		t.Fatalf("ValidateHeader(NEF TIFF family bytes) error = %v", err)
	}
}
