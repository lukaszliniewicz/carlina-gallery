package releasepack

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"sync"
)

func validCommand(parent context.Context, request Command) bool {
	return parent != nil && parent.Err() == nil && request.Timeout > 0 && request.OutputLimit > 0 &&
		filepath.IsAbs(request.Path) && filepath.Clean(request.Path) == request.Path &&
		request.Dir != "" && filepath.IsAbs(request.Dir) && filepath.Clean(request.Dir) == request.Dir
}

func newCappedOutput(limit int, exceededSignal chan struct{}) (*cappedBuffer, *cappedBuffer) {
	var once sync.Once
	return &cappedBuffer{limit: limit, exceededSignal: exceededSignal, exceededOnce: &once},
		&cappedBuffer{limit: limit, exceededSignal: exceededSignal, exceededOnce: &once}
}

type cappedBuffer struct {
	bytes.Buffer
	limit          int
	exceeded       bool
	exceededSignal chan struct{}
	exceededOnce   *sync.Once
}

func (buffer *cappedBuffer) Write(value []byte) (int, error) {
	if buffer == nil || buffer.exceeded || len(value) > buffer.limit-buffer.Len() {
		if buffer != nil {
			buffer.exceeded = true
			if buffer.exceededOnce != nil && buffer.exceededSignal != nil {
				buffer.exceededOnce.Do(func() { close(buffer.exceededSignal) })
			}
		}
		return 0, errors.New("command output limit")
	}
	return buffer.Buffer.Write(value)
}
