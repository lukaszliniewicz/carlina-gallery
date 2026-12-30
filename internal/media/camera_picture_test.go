package media

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
)

// cameraRunner stands in for the programs that read a RAW file with a JPEG in it. The
// developed photo has 4284 by 2844 pixels, and the JPEG, which lies on its side, 4256 by
// 2832.
type cameraRunner struct {
	// says and fails are the answer of the program that looks for the JPEG.
	says  string
	fails error
	// broken is a part of the name of a file that cannot be decoded, for the reason why.
	broken, why string
	decoded     []string
}

func (runner *cameraRunner) Run(_ context.Context, command string, args ...string) ([]byte, error) {
	switch {
	case args[0] == "--camera-picture":
		return []byte(runner.says), runner.fails
	case args[0] == "--capture-metadata":
		return rawCaptureTestJSON("present", "2026:08:04 12:34:56", "absent", "", "absent", ""), nil
	case args[0] == "--inspection-json-v1" && args[1] == "raw":
		return inspectionHeaderJSON(map[string]string{"width": "2844", "height": "4284", "bands": "3", "interpretation": "rgb16"}), nil
	case args[0] == "--inspection-json-v1":
		return inspectionHeaderJSON(map[string]string{"width": "4256", "height": "2832", "bands": "3", "interpretation": "srgb", "orientation": "8"}), nil
	}
	runner.decoded = append(runner.decoded, args[1])
	if runner.broken != "" && strings.Contains(args[1], runner.broken) {
		return []byte(runner.why), errors.New("exit status 1")
	}
	return []byte("42\n"), nil
}

func TestRawPhotosAreReadFromTheJPEGOfTheCamera(t *testing.T) {
	t.Parallel()
	const developed, camera = int64(128<<20 + 2844*4284*20), int64(128<<20 + 4256*2832*8)
	for name, test := range map[string]struct {
		runner        cameraRunner
		width, height int
		read          []string
		memory        []int64
		code          string
	}{
		"whole photo":       {cameraRunner{says: "2832 4256\n"}, 2832, 4256, []string{"camera.jpg"}, []int64{camera}, ""},
		"none in the file":  {cameraRunner{}, 2844, 4284, []string{"source.nef"}, []int64{developed}, ""},
		"unreadable answer": {cameraRunner{says: "none\n"}, 2844, 4284, []string{"source.nef"}, []int64{developed}, ""},
		"file not understood": {cameraRunner{says: "libraw capture error: open_file\n", fails: errors.New("exit status 1")},
			2844, 4284, []string{"source.nef"}, []int64{developed}, ""},
		"damaged JPEG": {cameraRunner{says: "2832 4256\n", broken: "camera.jpg", why: "premature end of JPEG image"},
			2844, 4284, []string{"camera.jpg", "source.nef"}, []int64{camera, developed}, ""},
		"no memory for the JPEG": {cameraRunner{says: "2832 4256\n", broken: "camera.jpg", why: "out of memory"},
			0, 0, []string{"camera.jpg"}, []int64{camera}, CodeToolResources},
		"no space for the JPEG": {cameraRunner{says: "libraw camera picture error: No space left on device\n", fails: errors.New("exit status 1")},
			0, 0, nil, nil, "media.temporary_storage"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			inspector, err := newVIPSInspector(InspectionOptions{RawCaptureMetadataCommand: "helper", TemporaryRoot: root}, &test.runner)
			if err != nil {
				t.Fatal(err)
			}
			source := rawInspectionSource(imageformat.FormatNEF)
			var memory []int64
			held, handedOver := 0, photoFile{}
			source.Reserve = func(bytes int64) (func(), error) {
				memory, held = append(memory, bytes), held+1
				return func() { held-- }, nil
			}
			source.Then = func(original Original) {
				handedOver = original.verified
				if held != 1 {
					t.Errorf("memory is held %d times while the previews are made", held)
				}
			}
			inspection, err := inspector.Inspect(t.Context(), source)
			var read []string
			for _, input := range test.runner.decoded {
				name, options, _ := strings.Cut(input[strings.LastIndex(input, "/")+1:], "[")
				if read = append(read, name); strings.Contains(options, "bitdepth=16") != (name == "source.nef") {
					t.Errorf("%s is read with %s", name, options)
				}
			}
			if !slices.Equal(read, test.read) || !slices.Equal(memory, test.memory) || held != 0 {
				t.Errorf("read %v with memory %v, of which %d is kept; want %v and %v", read, memory, held, test.read, test.memory)
			}
			if left, err := os.ReadDir(root); err != nil || len(left) != 0 {
				t.Errorf("left behind: %v, %v", left, err)
			}
			if test.code != "" {
				if code, _, retryable := ClassifyInspectionError(err); code != test.code || !retryable {
					t.Errorf("error %q (%v), want %q, to be tried again", code, err, test.code)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if inspection.Width != test.width || inspection.Height != test.height {
				t.Errorf("the photo is %dx%d", inspection.Width, inspection.Height)
			}
			if inspection.CapturedLocal == nil {
				t.Error("the date of the RAW file is missing")
			}
			if last := read[len(read)-1]; !strings.HasSuffix(handedOver.path, last) || handedOver.raw != (last == "source.nef") {
				t.Errorf("the previews are made from %+v", handedOver)
			}
		})
	}
}

// A photo keeps the picture that it was inspected with. Whoever marks faces or zooms in
// must not find something else than the previews show.
func TestTheSizeOfARawPhotoSaysWhichPictureIsMeant(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		answer        string
		fails         error
		width, height int
		want, code    string
	}{
		"the JPEG of the camera": {"2832 4256\n", nil, 2832, 4256, "camera.jpg[access=sequential,fail-on=error]", ""},
		"the developed photo":    {"2832 4256\n", nil, 2844, 4284, "source.nef[access=sequential,fail-on=error,bitdepth=16]", ""},
		"none in the file":       {"", nil, 2844, 4284, "source.nef[access=sequential,fail-on=error,bitdepth=16]", ""},
		"no space for the JPEG":  {"No space left on device\n", errors.New("exit status 1"), 2832, 4256, "", "media.temporary_storage"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			previews := &previewRunner{}
			renderer, root := previewRenderer(t, commandRunnerFunc(func(ctx context.Context, command string, args ...string) ([]byte, error) {
				if command == "helper" {
					return []byte(test.answer), test.fails
				}
				return previews.Run(ctx, command, args...)
			}))
			renderer.options.CameraPictureCommand = "helper"
			err := renderer.RenderPreviews(t.Context(), previewSource([]byte("photo"), test.width, test.height, imageformat.FormatNEF),
				[]PreviewSize{PreviewSmall}, balancedJPEG, func(PreviewFile) error { return nil })
			if test.code != "" {
				if code, _, retryable := ClassifyRenderError(err); code != test.code || !retryable {
					t.Errorf("error %q (%v), want %q, to be tried again", code, err, test.code)
				}
			} else if err != nil {
				t.Fatal(err)
			} else if input := previews.calls[0][1]; !strings.HasSuffix(input, "/"+test.want) {
				t.Errorf("the previews are made from %s", input)
			}
			assertEmptyDirectory(t, root)
		})
	}
}
