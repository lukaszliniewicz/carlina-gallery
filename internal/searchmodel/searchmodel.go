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
	"encoding/binary"
	"path/filepath"
	"strconv"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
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
)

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
	*Files
	Texts
}

// New starts nothing yet.
func New(directory string, threads int) *Model {
	return &Model{Files: NewFiles(directory), Texts: NewTexts(Program, filepath.Join(directory, textsFile), threads)}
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
