//go:build linux

package cpuinstall

import (
	"bytes"
	"context"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

type command struct {
	path    string
	args    []string
	timeout time.Duration
}
type runner func(context.Context, command) ([]byte, error)

const commandOutputLimit = 64 << 10

// A cap is shared by stdout/stderr. Exceeding it kills the whole child group;
// none of the captured diagnostics is ever returned to the public API.
type commandOutput struct {
	mu       sync.Mutex
	stdout   bytes.Buffer
	used     int
	exceeded bool
	signal   chan struct{}
}
type outputWriter struct {
	output *commandOutput
	stdout bool
}

func (w outputWriter) Write(b []byte) (int, error) {
	w.output.mu.Lock()
	defer w.output.mu.Unlock()
	remaining := commandOutputLimit - w.output.used
	if len(b) > remaining {
		if !w.output.exceeded {
			w.output.exceeded = true
			close(w.output.signal)
		}
		if remaining > 0 && w.stdout {
			_, _ = w.output.stdout.Write(b[:remaining])
		}
		w.output.used = commandOutputLimit
		return len(b), nil
	}
	w.output.used += len(b)
	if w.stdout {
		_, _ = w.output.stdout.Write(b)
	}
	return len(b), nil
}
func runCommand(parent context.Context, c command) ([]byte, error) {
	if parent == nil || parent.Err() != nil {
		return nil, ErrCanceled
	}
	if c.timeout <= 0 || c.timeout > 10*time.Minute {
		return nil, ErrCommand
	}
	ctx, cancel := context.WithTimeout(parent, c.timeout)
	defer cancel()
	output := &commandOutput{signal: make(chan struct{})}
	cmd := exec.Command(c.path, c.args...)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=/nonexistent", "LANG=C.UTF-8", "LC_ALL=C.UTF-8", "DEBIAN_FRONTEND=noninteractive"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = time.Second
	cmd.Stdout = outputWriter{output, true}
	cmd.Stderr = outputWriter{output, false}
	if cmd.Start() != nil {
		return nil, ErrCommand
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	kill := func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	select {
	case e := <-done:
		// This installer never authorizes persistent descendants, even when a
		// command exits successfully or WaitDelay closes inherited pipes.
		kill()
		output.mu.Lock()
		defer output.mu.Unlock()
		if ctx.Err() != nil {
			return nil, ErrCanceled
		}
		if e != nil || output.exceeded {
			return nil, ErrCommand
		}
		return append([]byte(nil), output.stdout.Bytes()...), nil
	case <-output.signal:
		kill()
		<-done
		return nil, ErrCommand
	case <-ctx.Done():
		kill()
		<-done
		return nil, ErrCanceled
	}
}
