//go:build linux

package releasepack

import (
	"bytes"
	"context"
	"io"
	"os/exec"
	"syscall"
)

// Run uses a separate process group, so cancellation also terminates local
// npm/go descendants rather than leaving them running in the operation root.
func (ExecRunner) Run(parent context.Context, request Command) ([]byte, error) {
	if !validCommand(parent, request) {
		return nil, ErrCommand
	}
	ctx, cancel := context.WithTimeout(parent, request.Timeout)
	defer cancel()
	outputExceeded := make(chan struct{})
	stdout, stderr := newCappedOutput(request.OutputLimit, outputExceeded)
	command := exec.Command(request.Path, request.Args...)
	command.Dir = request.Dir
	command.Env = append([]string(nil), request.Env...)
	command.Stdin = bytes.NewReader(request.Stdin)
	command.Stdout = stdout
	command.Stderr = stderr
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := command.Start(); err != nil {
		return nil, ErrCommand
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	select {
	case err := <-done:
		if err != nil || stdout.exceeded || stderr.exceeded {
			return nil, ErrCommand
		}
		return append([]byte(nil), stdout.Bytes()...), nil
	case <-outputExceeded:
		terminateProcessGroup(command)
		<-done
		return nil, ErrCommand
	case <-ctx.Done():
		terminateProcessGroup(command)
		<-done
		return nil, ErrCommand
	}
}

func terminateProcessGroup(command *exec.Cmd) {
	if command != nil && command.Process != nil {
		_ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
	}
}

// RunStream is intentionally separate from Run: raw committed Git blobs are
// source-data streams, not diagnostic command output. The caller applies file
// and total-size limits while stderr remains capped and private.
func (ExecRunner) RunStream(parent context.Context, request Command, consume func(io.Reader) error) error {
	if !validCommand(parent, request) || consume == nil {
		return ErrCommand
	}
	ctx, cancel := context.WithTimeout(parent, request.Timeout)
	defer cancel()
	outputExceeded := make(chan struct{})
	_, stderr := newCappedOutput(request.OutputLimit, outputExceeded)
	command := exec.Command(request.Path, request.Args...)
	command.Dir = request.Dir
	command.Env = append([]string(nil), request.Env...)
	command.Stdin = bytes.NewReader(request.Stdin)
	stdout, err := command.StdoutPipe()
	if err != nil {
		return ErrCommand
	}
	command.Stderr = stderr
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := command.Start(); err != nil {
		return ErrCommand
	}
	readDone := make(chan error, 1)
	go func() { readDone <- consume(stdout) }()
	select {
	case readErr := <-readDone:
		if readErr != nil {
			terminateProcessGroup(command)
			_ = command.Wait()
			return ErrCommand
		}
		// Wait closes an StdoutPipe, so it must start only after the consumer
		// has drained the exact cat-file protocol stream.
		waitDone := make(chan error, 1)
		go func() { waitDone <- command.Wait() }()
		select {
		case waitErr := <-waitDone:
			if waitErr != nil || stderr.exceeded {
				return ErrCommand
			}
			return nil
		case <-outputExceeded:
			terminateProcessGroup(command)
			<-waitDone
			return ErrCommand
		case <-ctx.Done():
			terminateProcessGroup(command)
			<-waitDone
			return ErrCommand
		}
	case <-outputExceeded:
		terminateProcessGroup(command)
		_ = command.Wait()
		<-readDone
		return ErrCommand
	case <-ctx.Done():
		terminateProcessGroup(command)
		_ = command.Wait()
		<-readDone
		return ErrCommand
	}
}
