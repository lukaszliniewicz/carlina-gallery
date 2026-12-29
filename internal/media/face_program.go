package media

import (
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"os/exec"
	"strconv"
	"sync"
	"time"
)

const (
	// faceSearchTimeout is far above the tenth of a second that a photo takes.
	faceSearchTimeout = time.Minute
	// faceProgramIdle is how long the program keeps its memory, about 100 MB, after
	// the last photo.
	faceProgramIdle = time.Minute
)

// faceDetector says for each picture where it sees faces.
type faceDetector interface {
	find(context.Context, []rgb) ([][]candidate, error)
}

// faceProgram is scripts/faces.c. It keeps running between two photos, because it
// takes longer to load the model than to use it. After any problem, the next photo
// gets a new process.
type faceProgram struct {
	command string
	model   string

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

func newFaceProgram(command, model string) *faceProgram {
	return &faceProgram{command: command, model: model}
}

func (program *faceProgram) find(ctx context.Context, pictures []rgb) ([][]candidate, error) {
	program.mutex.Lock()
	defer program.mutex.Unlock()
	if err := program.start(); err != nil {
		return nil, withCause(renderFailure("media.tool_unavailable", "the program that finds faces does not start", true), err, nil)
	}
	limited, cancel := context.WithTimeout(ctx, faceSearchTimeout)
	defer cancel()
	process := program.process
	inTime := context.AfterFunc(limited, func() { _ = process.Process.Kill() })
	found := make([][]candidate, len(pictures))
	var err error
	for index, picture := range pictures {
		if err = program.ask(picture, &found[index]); err != nil {
			break
		}
	}
	inTime()
	if err == nil && limited.Err() == nil {
		program.idle.Reset(faceProgramIdle)
		return found, nil
	}
	ended, said := program.stop(), program.said.text
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case limited.Err() != nil:
		return nil, renderFailure("media.faces_timeout", "the search for faces took too long", true)
	case outOfResources(ended, said):
		return nil, withCause(renderFailure(CodeToolResources, "the search for faces ran out of memory", true), cmp.Or(ended, err), said)
	}
	return nil, withCause(renderFailure("media.faces_failed", "the search for faces failed", true), cmp.Or(ended, err), said)
}

func (program *faceProgram) ask(picture rgb, found *[]candidate) error {
	size := binary.NativeEndian.AppendUint32(nil, uint32(picture.width))
	size = binary.NativeEndian.AppendUint32(size, uint32(picture.height))
	if _, err := program.input.Write(size); err != nil {
		return err
	}
	if _, err := program.input.Write(picture.pixels); err != nil {
		return err
	}
	return program.answers.Decode(found)
}

func (program *faceProgram) start() error {
	if program.process != nil {
		return nil
	}
	process := exec.Command(program.command, "find", program.model, strconv.FormatFloat(minimumFaceScore, 'f', -1, 64))
	process.Dir = "/"
	process.Env = nativeRuntimeEnvironment()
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
