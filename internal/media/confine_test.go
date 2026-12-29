package media

import (
	"slices"
	"testing"
)

func TestAProgramGetsTheFilesThatItsArgumentsName(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		arguments []string
		options   []string
		temporary string
	}{
		{"nothing", []string{"--version"}, nil, ""},
		{
			"private folders", []string{"thumbnail", "/tmp/carlina-for-one-photo-inspect-1/source.jpg[access=sequential]", "/tmp/carlina-for-one-photo-preview-2/large.v", "2560", "--output-profile", "/tmp/carlina-for-one-photo-preview-2/srgb.icc"},
			[]string{"-w", "/tmp/carlina-for-one-photo-inspect-1", "-w", "/tmp/carlina-for-one-photo-preview-2"}, "/tmp/carlina-for-one-photo-inspect-1",
		},
		{
			"files of the operator in folders with such names", []string{"/etc/carlina-colours/srgb.icc", "/srv/carlina-models-2/faces.onnx", "/tmp/carlina-for-one-photo-inspect-1/source.jpg"},
			[]string{"-r", "/etc/carlina-colours/srgb.icc", "-r", "/srv/carlina-models-2/faces.onnx", "-w", "/tmp/carlina-for-one-photo-inspect-1"}, "/tmp/carlina-for-one-photo-inspect-1",
		},
		{"a file elsewhere", []string{"find", "/models/carlina-gallery.onnx", "0.6"}, []string{"-r", "/models/carlina-gallery.onnx"}, ""},
		{"no profile", []string{"", "/tmp/carlina-for-one-photo-convert-3/preview.jxl"}, []string{"-w", "/tmp/carlina-for-one-photo-convert-3"}, "/tmp/carlina-for-one-photo-convert-3"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			options, temporary := limitsFor(test.arguments)
			if !slices.Equal(options, test.options) || temporary != test.temporary {
				t.Errorf("limits = %q with %q for temporary files, want %q with %q", options, temporary, test.options, test.temporary)
			}
		})
	}
}
