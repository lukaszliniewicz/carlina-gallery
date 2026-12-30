package media

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

func TestAProgramWritesInTheFolderForAPhoto(t *testing.T) {
	t.Parallel()
	folder, err := privateFolder(t.TempDir(), "inspect")
	if err != nil {
		t.Fatal(err)
	}
	if options, temporary := limitsFor([]string{filepath.Join(folder, "source.jpg")}); !slices.Equal(options, []string{"-w", folder}) || temporary != folder {
		t.Errorf("limits = %q with %q for temporary files, want %s", options, temporary, folder)
	}
}

// Whatever keeps a program from starting, it says nothing about the photo.
func TestAProgramThatDoesNotStart(t *testing.T) {
	t.Parallel()
	folder := t.TempDir()
	program := filepath.Join(folder, "program")
	if err := os.WriteFile(program, []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{"it is gone": filepath.Join(folder, "gone"), "nobody may run it": program, "it was never there": "carlina-nothing"} {
		err := exec.CommandContext(t.Context(), path).Run()
		for what, classify := range map[string]func(context.Context, error, []byte) error{
			"an inspection": func(ctx context.Context, err error, output []byte) error {
				return classifyCommandFailure(ctx, err, output, "media.decode_failed", "broken", false)
			},
			"a preview": classifyRenderCommandFailure, "zooming": classifyDeepZoomCommandFailure,
		} {
			if code, _, retryable := ClassifyRenderError(classify(t.Context(), err, nil)); code != "media.tool_unavailable" || !retryable {
				t.Errorf("%s: %s ends with %s, retryable %t", name, what, code, retryable)
			}
		}
	}
}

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
