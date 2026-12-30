package media

import (
	"context"
	"encoding/binary"
	"time"
)

// faceProgramIdle is how long the program keeps its memory after the last photo. It is
// about 100 MB, or 350 MB with BuffaloL.
const faceProgramIdle = time.Minute

// faceDetector says for each picture where it sees faces.
type faceDetector interface {
	find(context.Context, []rgb) ([][]candidate, error)
}

// faceDescriber has the numbers of a model for each picture of a face.
type faceDescriber interface {
	describe(context.Context, []rgb) ([][]float32, error)
}

// faceProgram is scripts/faces.c with one model.
type faceProgram struct{ *ModelProgram }

func newFaceProgram(command string, arguments ...string) faceProgram {
	return faceProgram{NewModelProgram("faces", faceProgramIdle, command, arguments...)}
}

func (program faceProgram) find(ctx context.Context, pictures []rgb) ([][]candidate, error) {
	return AskModel[[]candidate](ctx, program.ModelProgram, forModel(pictures)...)
}

func (program faceProgram) describe(ctx context.Context, pictures []rgb) ([][]float32, error) {
	return AskModel[[]float32](ctx, program.ModelProgram, forModel(pictures)...)
}

func forModel(pictures []rgb) [][]byte {
	questions := make([][]byte, len(pictures))
	for index, picture := range pictures {
		question := make([]byte, 0, 8+len(picture.pixels))
		question = binary.NativeEndian.AppendUint32(question, uint32(picture.width))
		question = binary.NativeEndian.AppendUint32(question, uint32(picture.height))
		questions[index] = append(question, picture.pixels...)
	}
	return questions
}
