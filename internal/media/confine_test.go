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
			"private folders", []string{"thumbnail", "/tmp/carlina-inspect-1/source.jpg[access=sequential]", "/tmp/carlina-preview-2/large.v", "2560", "--output-profile", "/tmp/carlina-preview-2/srgb.icc"},
			[]string{"-w", "/tmp/carlina-inspect-1", "-w", "/tmp/carlina-preview-2"}, "/tmp/carlina-inspect-1",
		},
		{"a file elsewhere", []string{"find", "/models/carlina-gallery.onnx", "0.6"}, []string{"-r", "/models/carlina-gallery.onnx"}, ""},
		{"no profile", []string{"", "/tmp/carlina-convert-3/preview.jxl"}, []string{"-w", "/tmp/carlina-convert-3"}, "/tmp/carlina-convert-3"},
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
