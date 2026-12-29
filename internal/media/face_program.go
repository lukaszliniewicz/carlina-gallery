package media

import (
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"os/exec"
	"sync"
	"time"
)

const (
	// faceProgramTimeout and facePictureTimeout, for every picture on top of it, are far
	// above the tenth of a second that one takes. A photo of a crowd has hundreds of
	// faces to describe.
	faceProgramTimeout = time.Minute
	facePictureTimeout = time.Second
	// faceProgramIdle is how long the program keeps its memory, about 100 MB, after
	// the last photo.
	faceProgramIdle = time.Minute
)

// faceDetector says for each picture where it sees faces.
type faceDetector interface {
	find(context.Context, []rgb) ([][]candidate, error)
}

// faceDescriber has the numbers of a model for each picture of a face.
type faceDescriber interface {
	describe(context.Context, []rgb) ([][]float32, error)
}

// faceProgram is scripts/faces.c with one model. It keeps running between two
// photos, because it takes longer to load the model than to use it. After any
// problem, the next photo gets a new process.
type faceProgram struct {
	command   string
	arguments []string

	mutex   sync.Mutex // One photo at a time.
	process *exec.Cmd  // It is nil while the program does not run.
	input   io.WriteCloser
	answers *json.Decoder
	said    *lastWords
	idle    *time.Timer
}

// lastWords keeps the end of what a program says about its problems. ONNX Runtime
// from Debian starts with pages of complaints that mean nothing.
type lastWords struct{ text []byte }

func (words *lastWords) Write(text []byte) (int, error) {
	words.text = append(words.text, text...)
	words.text = words.text[max(0, len(words.text)-causeLimit):]
	return len(text), nil
}

func newFaceProgram(command string, arguments ...string) *faceProgram {
	return &faceProgram{command: command, arguments: arguments}
}

func (program *faceProgram) find(ctx context.Context, pictures []rgb) ([][]candidate, error) {
	return askFaceProgram[[]candidate](ctx, program, pictures)
}

func (program *faceProgram) describe(ctx context.Context, pictures []rgb) ([][]float32, error) {
	return askFaceProgram[[]float32](ctx, program, pictures)
}

func askFaceProgram[Answer any](ctx context.Context, program *faceProgram, pictures []rgb) ([]Answer, error) {
	program.mutex.Lock()
	defer program.mutex.Unlock()
	if err := program.start(); err != nil {
		return nil, withCause(renderFailure("media.tool_unavailable", "the program for faces does not start", true), err, nil)
	}
	limited, cancel := context.WithTimeout(ctx, faceProgramTimeout+time.Duration(len(pictures))*facePictureTimeout)
	defer cancel()
	process := program.process
	inTime := context.AfterFunc(limited, func() { _ = process.Process.Kill() })
	answers := make([]Answer, len(pictures))
	var err error
	for index, picture := range pictures {
		if err = program.ask(picture, &answers[index]); err != nil {
			break
		}
	}
	inTime()
	if err == nil && limited.Err() == nil {
		program.idle.Reset(faceProgramIdle)
		return answers, nil
	}
	ended, said := program.stop(), program.said.text
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case limited.Err() != nil:
		return nil, renderFailure("media.faces_timeout", "the program for faces took too long", true)
	case notStarted(ended, said):
		return nil, withCause(renderFailure("media.tool_unavailable", "the program for faces does not start", true), ended, said)
	case outOfResources(ended, said):
		return nil, withCause(renderFailure(CodeToolResources, "the program for faces ran out of memory", true), cmp.Or(ended, err), said)
	}
	return nil, withCause(renderFailure("media.faces_failed", "the program for faces failed", true), cmp.Or(ended, err), said)
}

func (program *faceProgram) ask(picture rgb, answer any) error {
	size := binary.NativeEndian.AppendUint32(nil, uint32(picture.width))
	size = binary.NativeEndian.AppendUint32(size, uint32(picture.height))
	if _, err := program.input.Write(size); err != nil {
		return err
	}
	if _, err := program.input.Write(picture.pixels); err != nil {
		return err
	}
	return program.answers.Decode(answer)
}

func (program *faceProgram) start() error {
	if program.process != nil {
		return nil
	}
	process := launch(context.Background(), program.command, program.arguments...) // It outlives the photo.
	input, err := process.StdinPipe()
	if err != nil {
		return err
	}
	output, err := process.StdoutPipe()
	if err != nil {
		return err
	}
	said := &lastWords{}
	process.Stderr = said
	if err := process.Start(); err != nil {
		return err
	}
	program.process, program.input, program.answers, program.said = process, input, json.NewDecoder(output), said
	program.idle = time.AfterFunc(faceProgramIdle, func() {
		program.mutex.Lock()
		defer program.mutex.Unlock()
		if program.process == process {
			_ = program.stop()
		}
	})
	return nil
}

// stop ends the input, which ends the program. The error says how it has ended
// before, if it did.
func (program *faceProgram) stop() error {
	program.idle.Stop()
	_ = program.input.Close()
	process := program.process
	late := time.AfterFunc(5*time.Second, func() { _ = process.Process.Kill() })
	defer late.Stop()
	program.process = nil
	return process.Wait()
}
