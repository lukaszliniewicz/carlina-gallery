package media

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"os/exec"
	"sync"
	"time"
)

// modelTimeout and questionTimeout, for every question on top of it, are far above what
// loading a model and one answer take. A photo of a crowd has hundreds of faces to
// describe.
const (
	modelTimeout    = time.Minute
	questionTimeout = time.Second
)

// ModelProgram is a program such as scripts/faces.c with one model. It keeps running
// between two questions, because it takes longer to load the model than to use it.
// After any problem, the next question gets a new process.
type ModelProgram struct {
	purpose   string
	idleTime  time.Duration
	command   string
	arguments []string
	// FinishAnswers lets the program finish an answer when its caller leaves. Otherwise the
	// program ends with it, and has to load the model again for the next one.
	FinishAnswers bool

	mutex   sync.Mutex // One caller at a time.
	process *exec.Cmd  // It is nil while the program does not run.
	input   io.WriteCloser
	answers *json.Decoder
	said    *lastWords
	idle    *time.Timer
	ends    time.Time // Without another question, the program ends then.
}

// lastWords keeps the end of what a program says about its problems. ONNX Runtime
// from Debian starts with pages of complaints that mean nothing.
type lastWords struct{ text []byte }

func (words *lastWords) Write(text []byte) (int, error) {
	words.text = append(words.text, text...)
	words.text = words.text[max(0, len(words.text)-causeLimit):]
	return len(text), nil
}

// NewModelProgram starts nothing yet. The purpose is one word for messages, and
// idleTime is how long the program keeps its memory after the last question.
func NewModelProgram(purpose string, idleTime time.Duration, command string, arguments ...string) *ModelProgram {
	return &ModelProgram{purpose: purpose, idleTime: idleTime, command: command, arguments: arguments}
}

// AskModel returns the answer to each question, which is a line of JSON.
func AskModel[Answer any](ctx context.Context, program *ModelProgram, questions ...[]byte) ([]Answer, error) {
	program.mutex.Lock()
	defer program.mutex.Unlock()
	// Whoever has given up while they waited here has no question any more. The program is there for the next one.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if program.FinishAnswers {
		ctx = context.WithoutCancel(ctx)
	}
	unavailable := renderFailure("media.tool_unavailable", "the program for "+program.purpose+" does not start", true)
	if err := program.start(); err != nil {
		return nil, withCause(unavailable, err, nil)
	}
	limited, cancel := context.WithTimeout(ctx, modelTimeout+time.Duration(len(questions))*questionTimeout)
	defer cancel()
	process := program.process
	inTime := context.AfterFunc(limited, func() { _ = process.Process.Kill() })
	answers := make([]Answer, len(questions))
	var err error
	for index, question := range questions {
		if _, err = program.input.Write(question); err == nil {
			err = program.answers.Decode(&answers[index])
		}
		if err != nil {
			break
		}
	}
	inTime()
	if err == nil && limited.Err() == nil {
		program.rest()
		return answers, nil
	}
	ended, said := program.stop(), program.said.text
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case limited.Err() != nil:
		return nil, renderFailure("media."+program.purpose+"_timeout", "the program for "+program.purpose+" took too long", true)
	case notStarted(ended, said):
		return nil, withCause(unavailable, ended, said)
	case outOfResources(ended, said):
		return nil, withCause(renderFailure(CodeToolResources, "the program for "+program.purpose+" ran out of memory", true), cmp.Or(ended, err), said)
	}
	return nil, withCause(renderFailure("media."+program.purpose+"_failed", "the program for "+program.purpose+" failed", true), cmp.Or(ended, err), said)
}

func (program *ModelProgram) start() error {
	if program.process != nil {
		return nil
	}
	process := launch(context.Background(), program.command, program.arguments...) // It outlives the question.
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
	program.idle = time.AfterFunc(program.idleTime, func() {
		program.mutex.Lock()
		defer program.mutex.Unlock()
		// There can have been an answer while this waited.
		if program.process == process && !time.Now().Before(program.ends) {
			_ = program.stop()
		}
	})
	return nil
}

// rest keeps the program for the next question, but not for ever.
func (program *ModelProgram) rest() {
	program.ends = time.Now().Add(program.idleTime)
	program.idle.Reset(program.idleTime)
}

// Close ends the program if it runs. Another question starts it again.
func (program *ModelProgram) Close() {
	program.mutex.Lock()
	defer program.mutex.Unlock()
	if program.process != nil {
		_ = program.stop()
	}
}

// stop ends the input, which ends the program. The error says how it has ended
// before, if it did.
func (program *ModelProgram) stop() error {
	program.idle.Stop()
	_ = program.input.Close()
	process := program.process
	late := time.AfterFunc(5*time.Second, func() { _ = process.Process.Kill() })
	defer late.Stop()
	program.process = nil
	return process.Wait()
}
