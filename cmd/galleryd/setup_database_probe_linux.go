//go:build linux

package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setupcheck"
)

const setupDatabaseServiceIdentity = "nc-gallery"

type setupProcessIdentity struct {
	uid uint32
	gid uint32
}

type linuxSetupDatabaseProbeRunner struct {
	executable func() (string, error)
	identity   func() (setupProcessIdentity, bool)
	runChild   func(context.Context, string, setupProcessIdentity) ([]byte, error)
}

func newSetupDatabaseProbeRunner() setupDatabaseProbeRunner {
	return linuxSetupDatabaseProbeRunner{executable: os.Executable, identity: lookupSetupDatabaseServiceIdentity, runChild: runSetupDatabaseProbeChild}
}

func (runner linuxSetupDatabaseProbeRunner) probe(ctx context.Context) setupcheck.DatabaseObservation {
	if ctx == nil || runner.executable == nil || runner.identity == nil || runner.runChild == nil {
		return blockedSetupDatabaseObservation()
	}
	executable, err := runner.executable()
	if err != nil || !filepath.IsAbs(executable) || filepath.Clean(executable) != executable {
		return blockedSetupDatabaseObservation()
	}
	identity, ok := runner.identity()
	if !ok || identity.uid == 0 || identity.gid == 0 {
		return blockedSetupDatabaseObservation()
	}
	childContext, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	output, err := runner.runChild(childContext, executable, identity)
	if err != nil {
		return blockedSetupDatabaseObservation()
	}
	observation, ok := decodeSetupDatabaseProbeDTO(output)
	if !ok {
		return blockedSetupDatabaseObservation()
	}
	return observation
}

func lookupSetupDatabaseServiceIdentity() (setupProcessIdentity, bool) {
	entry, err := user.Lookup(setupDatabaseServiceIdentity)
	if err != nil {
		return setupProcessIdentity{}, false
	}
	uid, uidErr := strconv.ParseUint(entry.Uid, 10, 32)
	gid, gidErr := strconv.ParseUint(entry.Gid, 10, 32)
	if uidErr != nil || gidErr != nil || uid == 0 || gid == 0 {
		return setupProcessIdentity{}, false
	}
	return setupProcessIdentity{uid: uint32(uid), gid: uint32(gid)}, true
}

func runningAsSetupDatabaseServiceIdentity() bool {
	identity, ok := lookupSetupDatabaseServiceIdentity()
	return ok && uint32(os.Geteuid()) == identity.uid && uint32(os.Getegid()) == identity.gid
}

func runSetupDatabaseProbeChild(ctx context.Context, executable string, identity setupProcessIdentity) ([]byte, error) {
	if ctx == nil || !filepath.IsAbs(executable) || filepath.Clean(executable) != executable || identity.uid == 0 || identity.gid == 0 {
		return nil, errors.New("database probe unavailable")
	}
	stdout := newSetupProbeBoundedOutput(maxSetupDatabaseProbeDTO)
	stderr := newSetupProbeBoundedOutput(maxSetupDatabaseProbeDTO)
	command := exec.CommandContext(ctx, executable, "setup", "database-probe")
	command.Env = []string{"LC_ALL=C", "LANG=C"}
	command.Stdout = stdout
	command.Stderr = stderr
	command.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: identity.uid, Gid: identity.gid, Groups: []uint32{}}}
	if err := command.Run(); err != nil || ctx.Err() != nil || stdout.Truncated() || stderr.Truncated() {
		return nil, errors.New("database probe child failed")
	}
	return stdout.Bytes(), nil
}

type setupProbeBoundedOutput struct {
	mu        sync.Mutex
	data      []byte
	limit     int
	truncated bool
}

func newSetupProbeBoundedOutput(limit int) *setupProbeBoundedOutput {
	return &setupProbeBoundedOutput{data: make([]byte, 0, min(limit, 512)), limit: limit}
}

func (output *setupProbeBoundedOutput) Write(data []byte) (int, error) {
	output.mu.Lock()
	defer output.mu.Unlock()
	written := len(data)
	remaining := output.limit - len(output.data)
	if remaining <= 0 {
		output.truncated = output.truncated || written > 0
		return written, nil
	}
	if len(data) > remaining {
		output.data = append(output.data, data[:remaining]...)
		output.truncated = true
		return written, nil
	}
	output.data = append(output.data, data...)
	return written, nil
}

func (output *setupProbeBoundedOutput) Truncated() bool {
	output.mu.Lock()
	defer output.mu.Unlock()
	return output.truncated
}

func (output *setupProbeBoundedOutput) Bytes() []byte {
	output.mu.Lock()
	defer output.mu.Unlock()
	return append([]byte(nil), output.data...)
}
