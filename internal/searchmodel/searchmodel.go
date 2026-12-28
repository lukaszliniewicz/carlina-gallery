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
	"strconv"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
)

const (
	// Program is the name of scripts/search.c in the image.
	Program = "carlina-search"
	// Dimension is how many numbers the model has for a picture or a text.
	Dimension = 768

	// The model for pictures keeps 0.8 GB until its program ends, and that for texts
	// 0.5 GB. The first search after that waits for one more second.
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
	return Texts{media.NewModelProgram("search", textsIdle, command, "texts", file, strconv.Itoa(threads))}
}

// Embed returns the numbers for a text. If the caller leaves, the program still comes to
// its end with the text, because it would have to load the model again otherwise.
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
		numbers, err = ask(context.WithoutCancel(ctx), texts.program, question)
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

func ask(ctx context.Context, program *media.ModelProgram, question []byte) ([]float32, error) {
	answers, err := media.AskModel[[]float32](ctx, program, question)
	if err != nil {
		return nil, err
	}
	return answers[0], nil
}
