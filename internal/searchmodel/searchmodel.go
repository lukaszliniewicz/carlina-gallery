// Package searchmodel runs the model with which the gallery itself searches by what a
// photo shows: SigLIP2 ViT-B/16. Pictures and texts have a file each, which
// scripts/make_search_model.py makes and scripts/search.c runs, in a process without a
// network that can read nothing but this file.
//
// How a picture is made small and how a text is cut into pieces is as much a part of
// the model as its files. After a change of either, all photos have to be processed
// again.
package searchmodel

import (
	"context"
	"embed"
	"encoding/binary"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/modelfiles"
)

const (
	// Program is the name of scripts/search.c in the image.
	Program = "carlina-search"
	// Dimension is how many numbers the model has for a picture or a text.
	Dimension = 768
	// PicturesMemory is what the model for pictures takes, with some room.
	PicturesMemory = 800 << 20

	// The model for texts keeps 0.5 GB until its program ends. The first search after that
	// waits for one more second.
	picturesIdle = time.Minute
	textsIdle    = 10 * time.Minute

	// publishedAt is a release that has the files, LICENSE and NOTICE, and nothing else.
	// scripts/make_search_model.py makes them. Another model needs a release of its own,
	// because every gallery with this version looks for these files here.
	publishedAt = "https://github.com/lukaszliniewicz/carlina-gallery/releases/download/search-model-1/"

	picturesFile = "siglip2-pictures.onnx"
	textsFile    = "siglip2-texts.onnx"

	// Revision stands for the two files.
	Revision = "sha256:cd94ee06366fcf086ad514dfdc152ee85eac7a4bca7d776a6e4432c3722b3723+303a2ccf656ee570cbc6c81fdfc649f57c44e2771985dbbbfb156e5788a7a319"
)

var published = []modelfiles.File{
	{Name: picturesFile, Bytes: 97_907_536, SHA256: "cd94ee06366fcf086ad514dfdc152ee85eac7a4bca7d776a6e4432c3722b3723"},
	{Name: textsFile, Bytes: 286_208_674, SHA256: "303a2ccf656ee570cbc6c81fdfc649f57c44e2771985dbbbfb156e5788a7a319"},
}

//go:embed tiny/*.onnx
var tinyModels embed.FS

// Pictures is the half of the model that looks at pictures.
type Pictures struct{ program *media.ModelProgram }

// NewPictures starts nothing yet. It works with this many threads.
func NewPictures(command, file string, threads int) Pictures {
	return Pictures{media.NewModelProgram("search", picturesIdle, command, "pictures", file, strconv.Itoa(threads))}
}

// Embed returns the numbers for a JPEG or PNG. Of several calls at the same time, one
// uses the model while the others prepare their pictures.
func (pictures Pictures) Embed(ctx context.Context, contents []byte) ([]float32, error) {
	small, err := shrink(contents)
	if err != nil {
		return nil, err
	}
	return ask(ctx, pictures.program, small)
}

// Close gives the memory back. The next picture starts the program again.
func (pictures Pictures) Close() { pictures.program.Close() }

// Texts is the half of the model that reads what people look for.
type Texts struct{ program *media.ModelProgram }

// NewTexts starts nothing yet. It works with this many threads.
func NewTexts(command, file string, threads int) Texts {
	program := media.NewModelProgram("search", textsIdle, command, "texts", file, strconv.Itoa(threads))
	program.FinishAnswers = true
	return Texts{program}
}

// Embed returns the numbers for a text. If the caller leaves, the program still comes to
// its end with the text, because it would have to load the model again otherwise. A text
// that has not had its turn by then is left out.
func (texts Texts) Embed(ctx context.Context, text string) ([]float32, error) {
	question := make([]byte, 0, 4*textPieces)
	for _, number := range numbersOf(text) {
		question = binary.NativeEndian.AppendUint32(question, uint32(number))
	}
	var numbers []float32
	var err error
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		numbers, err = ask(ctx, texts.program, question)
	}()
	select {
	case <-answered:
		return numbers, err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Close gives the memory back. The next text starts the program again.
func (texts Texts) Close() { texts.program.Close() }

// Model is the model as the server has it: its files, and the half that reads texts. The
// other half is with the photos that come in, because it needs so much memory.
type Model struct {
	*modelfiles.Files
	Texts
	// Try finds out whether the program works on this computer. It is a field for tests.
	Try func(context.Context) error
}

// New starts nothing yet.
func New(directory string, threads int) *Model {
	return &Model{
		Files: modelfiles.New(directory, publishedAt, published...),
		Texts: NewTexts(Program, filepath.Join(directory, textsFile), threads),
		Try:   tryTinyModel,
	}
}

func tryTinyModel(ctx context.Context) error {
	model, err := tinyModels.ReadFile("tiny/pictures.onnx")
	if err != nil {
		return err
	}
	folder, err := os.MkdirTemp("", "search-model-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(folder) //nolint:errcheck
	file := filepath.Join(folder, "tiny.onnx")
	if err := os.WriteFile(file, model, 0o600); err != nil {
		return err
	}
	pictures := NewPictures(Program, file, 1)
	defer pictures.Close()
	_, err = ask(ctx, pictures.program, make([]byte, 3*pictureSide*pictureSide))
	return err
}

// PicturesIn returns the half that looks at pictures, for as long as the caller has
// PicturesMemory for it.
func PicturesIn(directory string, threads int) Pictures {
	return NewPictures(Program, filepath.Join(directory, picturesFile), threads)
}

func ask(ctx context.Context, program *media.ModelProgram, question []byte) ([]float32, error) {
	answers, err := media.AskModel[[]float32](ctx, program, question)
	if err != nil {
		return nil, err
	}
	return answers[0], nil
}
