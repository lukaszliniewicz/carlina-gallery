package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
)

// The test program also takes the place of the program that finds faces.
func TestMain(m *testing.M) {
	if len(os.Args) == 4 && os.Args[1] == "find" {
		pretendToFindFaces()
		return
	}
	os.Exit(m.Run())
}

const (
	crashingWidth = 13
	endlessWidth  = 14
)

// pretendToFindFaces answers with one place, whose numbers are those of the
// process and of the picture.
func pretendToFindFaces() {
	for {
		var size [2]uint32
		if binary.Read(os.Stdin, binary.NativeEndian, &size) != nil {
			return
		}
		pixels := make([]byte, 3*size[0]*size[1])
		if _, err := io.ReadFull(os.Stdin, pixels); err != nil {
			os.Exit(1)
		}
		switch size[0] {
		case crashingWidth:
			fmt.Fprintln(os.Stderr, strings.Repeat("noise\n", 1000)+"no face in /models/yunet.onnx")
			syscall.Exit(3) // Unlike os.Exit, this adds no words about coverage.
		case endlessWidth:
			time.Sleep(time.Hour)
		}
		_ = json.NewEncoder(os.Stdout).Encode([]candidate{{float64(os.Getpid()), float64(size[0]), float64(size[1]), float64(pixels[0])}})
	}
}

func plainRGB(width, height int, value byte) rgb {
	return rgb{width: width, height: height, pixels: bytes.Repeat([]byte{value}, 3*width*height)}
}

func TestTheFaceProgramStaysUntilItFails(t *testing.T) {
	t.Parallel()
	command, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	program := newFaceProgram(command, "find", "model", "0.6")
	find := func() float64 {
		t.Helper()
		found, err := program.find(t.Context(), []rgb{plainRGB(40, 30, 7), plainRGB(20, 15, 8)})
		if err != nil {
			t.Fatal(err)
		}
		process := found[0][0][0]
		want := [][]candidate{{{process, 40, 30, 7}}, {{process, 20, 15, 8}}}
		if !slices.EqualFunc(found, want, slices.Equal) {
			t.Fatalf("found %v, want %v", found, want)
		}
		return process
	}
	first := find()
	if second := find(); second != first {
		t.Error("the second photo got a process of its own")
	}

	_, err = program.find(t.Context(), []rgb{plainRGB(crashingWidth, 5, 0)})
	if code, _, retryable := ClassifyRenderError(err); code != "media.faces_failed" || !retryable {
		t.Errorf("a crash is reported as %q: %v", code, err)
	}
	if got := Cause(err); got != "exit status 3: no face in ..." {
		t.Errorf("cause for the log = %q", got)
	}
	afterCrash := find()
	if afterCrash == first {
		t.Error("the process is still there after its crash")
	}

	// Somebody has given up while others used the program, which stays for them.
	given, up := context.WithCancel(t.Context())
	up()
	if _, err := program.find(given, []rgb{plainRGB(40, 30, 7)}); !errors.Is(err, context.Canceled) {
		t.Errorf("error of a search that nobody waits for = %v", err)
	}
	if find() != afterCrash {
		t.Error("the process has ended because somebody gave up before their turn")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := program.find(ctx, []rgb{plainRGB(endlessWidth, 5, 0)}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error of an endless search = %v", err)
	}
	if find() == afterCrash {
		t.Error("the process is still there after an endless search")
	}
	if err := program.stop(); err != nil {
		t.Errorf("the program did not end with its input: %v", err)
	}

	_, err = newFaceProgram(filepath.Join(t.TempDir(), "missing")).find(t.Context(), []rgb{plainRGB(4, 4, 0)})
	if code, _, _ := ClassifyRenderError(err); code != "media.tool_unavailable" {
		t.Errorf("a missing program is reported as %q: %v", code, err)
	}
}

// An answer that comes when the time without questions is just over gives the program
// another one.
func TestTheFaceProgramStaysAfterALateAnswer(t *testing.T) {
	t.Parallel()
	command, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	program := NewModelProgram("faces", 500*time.Millisecond, command, "find", "model", "0.6")
	t.Cleanup(program.Close)
	process := func() float64 {
		t.Helper()
		found, err := faceProgram{program}.find(t.Context(), []rgb{plainRGB(40, 30, 7)})
		if err != nil {
			t.Fatal(err)
		}
		return found[0][0][0]
	}
	first := process()
	program.mutex.Lock() // as during a question
	time.Sleep(700 * time.Millisecond)
	program.rest()
	program.mutex.Unlock()
	time.Sleep(50 * time.Millisecond)
	if process() != first {
		t.Error("the program has ended right after an answer")
	}
	time.Sleep(900 * time.Millisecond)
	if process() == first {
		t.Error("the program does not end when nobody needs it")
	}
}

func face(x, y, width, height, score float64) candidate {
	return candidate{x, y, width, height, x, y, x, y, x, y, x, y, x, y, score}
}

func TestMergeCandidatesKeepsTheBestOfEveryFace(t *testing.T) {
	t.Parallel()
	closeUp, neighbour := face(100, 100, 600, 800, 0.9), face(710, 100, 500, 800, 0.8)
	got := mergeCandidates([]candidate{
		face(110, 90, 590, 780, 0.7),  // the same face again
		neighbour,                     // beside it
		face(200, 300, 300, 300, 0.7), // a part of the first one
		closeUp,
	})
	if !slices.Equal(got, []candidate{closeUp, neighbour}) {
		t.Errorf("faces = %v", got)
	}
}

func TestDescribeFace(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name        string
		face        candidate
		box, cutOut image.Rectangle
		longest     int
	}{
		{"small face", face(500, 400, 60, 80, 0.9), image.Rect(500, 400, 560, 480), image.Rect(450, 360, 610, 520), 160},
		{"close-up", face(300, 200, 400, 512, 0.9), image.Rect(300, 200, 700, 712), image.Rect(0, 0, 1000, 800), 500},
		{"between pixels", face(300.1, 200.1, 256, 256, 0.9), image.Rect(300, 200, 556, 456), image.Rect(172, 72, 685, 585), 512},
		{"at the edge", face(-40, 100, 100, 100, 0.9), image.Rect(0, 100, 60, 200), image.Rect(0, 50, 110, 250), 200},
	} {
		got, area := describeFace(test.face, 1000, 800)
		if longest, _, _ := strings.Cut(cut("photo.v", "face.jpg", area, test.face.longerSide())[2], ","); area != test.cutOut || longest != strconv.Itoa(test.longest) {
			t.Errorf("%s: cut-out = %v with %s pixels, want %v with %d", test.name, area, longest, test.cutOut, test.longest)
		}
		if want := part(test.box, image.Rect(0, 0, 1000, 800)); got.Box != want {
			t.Errorf("%s: box = %v, want %v", test.name, got.Box, want)
		}
	}
	if _, area := describeFace(face(-50, 10, 40, 40, 0.9), 1000, 800); !area.Empty() {
		t.Errorf("a face outside the photo has the cut-out %v", area)
	}
}

func TestReadRGB(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "picture.v")
	pixels := []byte{10, 20, 30, 40, 50, 60}
	if err := os.WriteFile(path, libvipsFile(2, 1, 3, append(pixels, "<xml/>"...)), 0o600); err != nil {
		t.Fatal(err)
	}
	picture, err := readRGB(path)
	if err != nil || picture.Bounds() != image.Rect(0, 0, 2, 1) || !bytes.Equal(picture.pixels, pixels) ||
		picture.At(1, 0) != (color.RGBA{R: 40, G: 50, B: 60, A: 255}) {
		t.Errorf("picture = %v, %v", picture, err)
	}
	for name, contents := range map[string][]byte{
		"without all its pixels": libvipsFile(2, 2, 3, pixels),
		"with transparency":      libvipsFile(1, 1, 4, pixels),
	} {
		if err := os.WriteFile(path, contents, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := readRGB(path); err == nil {
			t.Errorf("a file %s was read", name)
		}
	}
}

// libvipsFile is a picture with 8 bits for each colour as libvips stores it.
func libvipsFile(width, height, bands int, pixels []byte) []byte {
	header := make([]byte, 64)
	binary.BigEndian.PutUint32(header, 0xb6a6f208)
	for offset, value := range map[int]int{4: width, 8: height, 12: bands} {
		binary.LittleEndian.PutUint32(header[offset:], uint32(value))
	}
	return append(header, pixels...)
}

// faceTools takes the place of the program that makes several pictures.
type faceTools struct {
	calls  [][]string
	broken string // the picture that fails
}

func (tools *faceTools) Run(ctx context.Context, command string, arguments ...string) ([]byte, error) {
	tools.calls = append(tools.calls, arguments)
	file, _, _ := strings.Cut(arguments[2], "[")
	switch filepath.Base(file) {
	case tools.broken:
		return []byte("secret detail"), errors.New("exit status 1")
	case "decoded.v":
		return nil, os.WriteFile(arguments[5], libvipsFile(1024, 768, 3, make([]byte, 3*1024*768)), 0o600)
	default:
		return (&previewRunner{}).Run(ctx, command, arguments...)
	}
}

// fixedDetector sees the same places in every photo.
type fixedDetector struct {
	pictures []image.Point
	places   [][]candidate
	err      error
}

func (detector *fixedDetector) find(_ context.Context, pictures []rgb) ([][]candidate, error) {
	for _, picture := range pictures {
		detector.pictures = append(detector.pictures, image.Pt(picture.width, picture.height))
	}
	return detector.places, detector.err
}

func faceRenderer(t *testing.T, tools *faceTools, detector faceDetector) (*Renderer, string) {
	t.Helper()
	renderer, root := previewRenderer(t, tools)
	renderer.detector = detector
	return renderer, root
}

func TestFindFacesLooksAtTwoScales(t *testing.T) {
	t.Parallel()
	tools := &faceTools{}
	detector := &fixedDetector{places: [][]candidate{
		{face(100, 80, 10, 16, 0.8), face(500, 500, 5, 7, 0.9)}, // The second one is too small.
		{face(300, 40, 100, 150, 0.9)},
	}}
	renderer, root := faceRenderer(t, tools, detector)
	var got []Face
	err := renderer.FindFaces(t.Context(), previewSource([]byte("photo"), 4096, 3072, imageformat.FormatJPEG), func(faces []Face) error {
		got = faces
		for _, face := range faces {
			if _, err := os.Stat(face.Path); err != nil {
				t.Error(err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// The large face is cut out of the picture that was searched, which has enough
	// pixels of it, and the small one out of the original.
	cutOuts := tools.calls[len(tools.calls)-1]
	if len(cutOuts) != 7 || filepath.Base(cutOuts[1]) != "upright.v" || cutOuts[3] != "512,400,0,600,530" ||
		filepath.Base(cutOuts[4]) != "decoded.v" || cutOuts[6] != "128,356,288,128,128" {
		t.Errorf("cut-outs = %q", cutOuts)
	}
	if strings.Contains(cutOuts[2], "profile") {
		t.Errorf("the cut-out %q carries a profile", cutOuts[2])
	}
	if want := []image.Point{{X: 1024, Y: 768}, {X: 512, Y: 384}}; !slices.Equal(detector.pictures, want) {
		t.Errorf("searched pictures of %v, want %v", detector.pictures, want)
	}
	if len(got) != 2 || got[0].Pixels != 1200 || got[0].Box != (Box{X: 2400. / 4096, Y: 320. / 3072, Width: 800. / 4096, Height: 1200. / 3072}) ||
		got[1].Pixels != 64 || math.Abs(got[1].Landmarks[0]-400./4096) > 1e-9 {
		t.Errorf("faces = %+v", got)
	}
	assertEmptyDirectory(t, root)
}

// Without faces, the check of a JPEG is what makes the picture for its previews. Other
// photos are read completely first, and so is a JPEG that this does not work for.
func TestAJPEGIsReadOnceForItsPreviews(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		format  imageformat.Format
		shrinks bool
		want    []string
	}{
		"JPEG":                         {imageformat.FormatJPEG, true, []string{"header", "thumbnail", "pictures"}},
		"JPEG with unreadable colours": {imageformat.FormatJPEG, false, []string{"header", "thumbnail", "avg", "thumbnail"}},
		"PNG":                          {imageformat.FormatPNG, true, []string{"header", "avg", "thumbnail", "pictures"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			source := previewSource([]byte("photo"), 1600, 2400, test.format)
			fields := inspectionFieldFixture()
			fields["width"], fields["height"] = "2400", "1600"
			if test.format == imageformat.FormatPNG {
				fields["vips-loader"] = "pngload"
			}
			var calls []string
			var shrunk []string
			run := commandRunnerFunc(func(ctx context.Context, command string, arguments ...string) ([]byte, error) {
				switch {
				case arguments[0] == "avg":
					calls = append(calls, "avg")
					return []byte("42\n"), nil
				case arguments[0] == "thumbnail":
					calls, shrunk = append(calls, "thumbnail"), arguments
					if !test.shrinks {
						return []byte("secret detail"), errors.New("exit status 1")
					}
					return nil, nil
				case command == "test-pictures":
					calls = append(calls, "pictures")
					if arguments[1] != shrunk[2] {
						t.Errorf("the previews are made from %s, want %s", filepath.Base(arguments[1]), filepath.Base(shrunk[2]))
					}
					return (&previewRunner{}).Run(ctx, command, arguments...)
				}
				calls = append(calls, "header")
				return inspectionHeaderJSON(fields), nil
			})
			renderer, root := previewRenderer(t, run)
			inspector, err := newVIPSInspector(InspectionOptions{
				TemporaryRoot: t.TempDir(), PicturesCommand: "test-pictures", ICCProfile: renderer.options.ICCProfile, VIPSConcurrency: -1,
			}, run)
			if err != nil {
				t.Fatal(err)
			}
			sizes := []PreviewSize{PreviewSmall, PreviewMedium}
			used := false
			if _, err := inspector.Inspect(t.Context(), InspectionSource{
				Reader: source.Reader, Bytes: source.Bytes, SHA256: source.SHA256, Format: source.Format, Previews: sizes,
				Then: func(original Original) {
					used = true
					err := renderer.RenderPreviews(t.Context(), original, sizes, balancedJPEG, func(PreviewFile) error { return nil })
					if (err == nil) != test.shrinks {
						t.Errorf("RenderPreviews() = %v", err)
					}
				},
			}); err != nil {
				t.Fatalf("the photo is not accepted: %v", err)
			}
			if !used || !slices.Equal(calls, test.want) {
				t.Errorf("calls = %q, want %q", calls, test.want)
			}
			if shrunk[3] != "768" {
				t.Errorf("the picture is made with %s pixels, want as many as the largest preview has", shrunk[3])
			}
			assertEmptyDirectory(t, root)
		})
	}
}

// A photo that is read for the first time is decoded once, for the check of the
// file, its faces and its previews.
func TestFacesAndPreviewsShareOneDecoding(t *testing.T) {
	t.Parallel()
	source := previewSource([]byte("photo"), 16, 24, imageformat.FormatJPEG)
	tools := &faceTools{}
	renderer, root := faceRenderer(t, tools, &fixedDetector{})
	inspector, err := newVIPSInspector(InspectionOptions{
		TemporaryRoot: t.TempDir(), PicturesCommand: "test-pictures", ICCProfile: renderer.options.ICCProfile,
	}, commandRunnerFunc(func(ctx context.Context, command string, arguments ...string) ([]byte, error) {
		if command == "test-pictures" {
			return tools.Run(ctx, command, arguments...)
		}
		return inspectionHeaderJSON(inspectionFieldFixture()), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	used := false
	_, err = inspector.Inspect(t.Context(), InspectionSource{
		Reader: source.Reader, Bytes: source.Bytes, SHA256: source.SHA256, Format: source.Format, KeepPixels: true,
		Then: func(original Original) {
			used = true
			searched := false
			err := renderer.FindFaces(t.Context(), original, func(faces []Face) error {
				searched = len(faces) == 0
				return nil
			})
			if err != nil || !searched {
				t.Errorf("a photo without faces was not reported: %v", err)
			}
			if err := renderer.RenderPreviews(t.Context(), original, []PreviewSize{PreviewSmall}, balancedJPEG, func(PreviewFile) error { return nil }); err != nil {
				t.Error(err)
			}
			if len(tools.calls) != 2 || !strings.Contains(tools.calls[0][1], "fail-on=error") || tools.calls[1][1] != tools.calls[0][5] {
				t.Errorf("calls = %q", tools.calls)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !used {
		t.Error("nobody could use the pixels of the check")
	}
	assertEmptyDirectory(t, root)
}

func TestFindFacesReportsFailuresWithoutDetails(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name     string
		tools    faceTools
		detector fixedDetector
		code     string
	}{
		{"photo cannot be read", faceTools{broken: "decoded.v"}, fixedDetector{}, "media.preview_encode"},
		{"detector crashes", faceTools{}, fixedDetector{err: renderFailure("media.faces_failed", "the search for faces failed", true)}, "media.faces_failed"},
		{"detector talks nonsense", faceTools{}, fixedDetector{places: [][]candidate{{face(math.Inf(1), 0, 50, 50, 0.9)}}}, "media.faces_failed"},
		{"no cut-out", faceTools{broken: "0.jpg"}, fixedDetector{places: [][]candidate{{face(10, 10, 50, 50, 0.9)}}}, "media.preview_encode"},
	} {
		renderer, root := faceRenderer(t, &test.tools, &test.detector)
		err := renderer.FindFaces(t.Context(), previewSource([]byte("photo"), 1024, 768, imageformat.FormatJPEG), func([]Face) error {
			t.Errorf("%s: got faces", test.name)
			return nil
		})
		if code, message, _ := ClassifyRenderError(err); code != test.code || strings.Contains(message, "secret") {
			t.Errorf("%s: %q, %q", test.name, code, message)
		}
		assertEmptyDirectory(t, root)
	}
}
