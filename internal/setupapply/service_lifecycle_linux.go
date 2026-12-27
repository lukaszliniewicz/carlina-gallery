//go:build linux

package setupapply

import (
	"context"
	"errors"
	"github.com/lukaszliniewicz/carlina-gallery/internal/cpuinstall"
	"os"
	"os/exec"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimecontract"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

const (
	initialBaselineSystemctlCommand = "/usr/bin/systemctl"
	initialBaselineCommandTimeout   = 30 * time.Second
	maxInitialBaselineCommandOutput = 64 << 10
)

type initialBaselineLifecycleAction uint8

const (
	initialBaselineLifecycleStop initialBaselineLifecycleAction = iota + 1
	initialBaselineLifecycleDisable
	initialBaselineLifecycleDaemonReload
	initialBaselineLifecycleEnable
	initialBaselineLifecycleStart
)

type initialBaselineServiceLifecycle struct {
	requireRoot bool
	isRoot      func() bool
	run         func(context.Context, initialBaselineLifecycleAction) error
	runFor      func(context.Context, setup.InstallationDocument, initialBaselineLifecycleAction) error
}

func newInitialBaselineServiceLifecycleController() InitialBaselineServiceLifecycle {
	return newInitialBaselineServiceLifecycleForConfig(initialBaselineServiceLifecycle{
		requireRoot: true,
		isRoot:      func() bool { return os.Geteuid() == 0 },
		runFor: func(ctx context.Context, document setup.InstallationDocument, action initialBaselineLifecycleAction) error {
			if document.LocalAI && action == initialBaselineLifecycleStart {
				if err := verifyManagedCPUKey(document); err != nil {
					return ErrUnavailable
				}
				if err := cpuinstall.Verify(ctx); err != nil {
					return ErrUnavailable
				}
			}
			return runInitialBaselineSystemctlFor(ctx, document, action, initialBaselineCommandTimeout, runInitialBaselineCommand)
		},
	})
}

func newInitialBaselineServiceLifecycleForConfig(controller initialBaselineServiceLifecycle) *initialBaselineServiceLifecycle {
	return &controller
}

func (controller *initialBaselineServiceLifecycle) StopInitialBaseline(ctx context.Context, document setup.InstallationDocument) (InitialBaselineServiceLifecycleResult, error) {
	return controller.apply(ctx, document, initialBaselineLifecycleStop)
}

// DisableInitialBaseline is intentionally kept off the activation interface:
// only the fixed default-uninstall coordinator may remove this baseline's
// enablement. It still has no caller-selected units or command surface.
func (controller *initialBaselineServiceLifecycle) DisableInitialBaseline(ctx context.Context, document setup.InstallationDocument) (InitialBaselineServiceLifecycleResult, error) {
	return controller.apply(ctx, document, initialBaselineLifecycleDisable)
}

func (controller *initialBaselineServiceLifecycle) DaemonReloadInitialBaseline(ctx context.Context, document setup.InstallationDocument) (InitialBaselineServiceLifecycleResult, error) {
	return controller.apply(ctx, document, initialBaselineLifecycleDaemonReload)
}

func (controller *initialBaselineServiceLifecycle) EnableInitialBaseline(ctx context.Context, document setup.InstallationDocument) (InitialBaselineServiceLifecycleResult, error) {
	return controller.apply(ctx, document, initialBaselineLifecycleEnable)
}

func (controller *initialBaselineServiceLifecycle) StartInitialBaseline(ctx context.Context, document setup.InstallationDocument) (InitialBaselineServiceLifecycleResult, error) {
	return controller.apply(ctx, document, initialBaselineLifecycleStart)
}

func (controller *initialBaselineServiceLifecycle) apply(ctx context.Context, document setup.InstallationDocument, action initialBaselineLifecycleAction) (InitialBaselineServiceLifecycleResult, error) {
	if ctx == nil || ctx.Err() != nil || controller == nil || controller.isRoot == nil || (controller.run == nil && controller.runFor == nil) {
		return InitialBaselineServiceLifecycleResult{}, ErrUnavailable
	}
	if _, err := runtimecontract.UnitNamesFor(document); err != nil {
		return InitialBaselineServiceLifecycleResult{}, ErrInvalidInput
	}
	if controller.requireRoot && !controller.isRoot() {
		return InitialBaselineServiceLifecycleResult{}, ErrUnavailable
	}
	if !knownInitialBaselineLifecycleAction(action) {
		return InitialBaselineServiceLifecycleResult{}, ErrUnavailable
	}
	var err error
	if controller.runFor != nil {
		err = controller.runFor(ctx, document, action)
	} else {
		err = controller.run(ctx, action)
	}
	if err != nil {
		return InitialBaselineServiceLifecycleResult{}, ErrUnavailable
	}
	return InitialBaselineServiceLifecycleResult{Status: InitialBaselineServiceLifecycleStatusCompleted}, nil
}

func knownInitialBaselineLifecycleAction(action initialBaselineLifecycleAction) bool {
	switch action {
	case initialBaselineLifecycleStop, initialBaselineLifecycleDisable, initialBaselineLifecycleDaemonReload, initialBaselineLifecycleEnable, initialBaselineLifecycleStart:
		return true
	default:
		return false
	}
}

func runInitialBaselineSystemctl(ctx context.Context, action initialBaselineLifecycleAction, timeout time.Duration, execute func(context.Context, *exec.Cmd) error) error {
	return runInitialBaselineSystemctlUnits(ctx, runtimecontract.InitialBaselineLifecycleUnits(), action, timeout, execute)
}

func runInitialBaselineSystemctlFor(ctx context.Context, document setup.InstallationDocument, action initialBaselineLifecycleAction, timeout time.Duration, execute func(context.Context, *exec.Cmd) error) error {
	units, err := runtimecontract.InitialBaselineLifecycleUnitsFor(document)
	if err != nil {
		return ErrInvalidInput
	}
	return runInitialBaselineSystemctlUnits(ctx, units, action, timeout, execute)
}

func runInitialBaselineSystemctlUnits(ctx context.Context, units []string, action initialBaselineLifecycleAction, timeout time.Duration, execute func(context.Context, *exec.Cmd) error) error {
	if ctx == nil || ctx.Err() != nil || timeout <= 0 || execute == nil || !knownInitialBaselineLifecycleAction(action) {
		return ErrUnavailable
	}
	commandContext, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	args, ok := initialBaselineSystemctlArgsForUnits(units, action)
	if !ok {
		return ErrUnavailable
	}
	stdout := newInitialBaselineBoundedOutput(maxInitialBaselineCommandOutput)
	stderr := newInitialBaselineBoundedOutput(maxInitialBaselineCommandOutput)
	command := exec.CommandContext(commandContext, initialBaselineSystemctlCommand, args...)
	command.Dir = "/"
	// The executable is absolute and PATH is deliberately absent. Locale is
	// fixed even though this adapter does not parse output, so all descendants
	// see the same deterministic process contract.
	command.Env = []string{"LC_ALL=C", "LANG=C"}
	command.Stdout = stdout
	command.Stderr = stderr
	err := execute(commandContext, command)
	if commandContext.Err() != nil || stdout.Truncated() || stderr.Truncated() || err != nil {
		return ErrUnavailable
	}
	return nil
}

func runInitialBaselineCommand(_ context.Context, command *exec.Cmd) error {
	if command == nil {
		return errors.New("systemctl unavailable")
	}
	return command.Run()
}

func initialBaselineSystemctlArgs(action initialBaselineLifecycleAction) ([]string, bool) {
	return initialBaselineSystemctlArgsForUnits(runtimecontract.InitialBaselineLifecycleUnits(), action)
}

func initialBaselineSystemctlArgsForUnits(units []string, action initialBaselineLifecycleAction) ([]string, bool) {
	switch action {
	case initialBaselineLifecycleStop:
		return append([]string{"--no-pager", "stop"}, units...), true
	case initialBaselineLifecycleDisable:
		return append([]string{"--no-pager", "disable"}, units...), true
	case initialBaselineLifecycleDaemonReload:
		return []string{"--no-pager", "daemon-reload"}, true
	case initialBaselineLifecycleEnable:
		return append([]string{"--no-pager", "enable"}, units...), true
	case initialBaselineLifecycleStart:
		return append([]string{"--no-pager", "start"}, units...), true
	default:
		return nil, false
	}
}

type initialBaselineBoundedOutput struct {
	data      []byte
	limit     int
	truncated bool
}

func newInitialBaselineBoundedOutput(limit int) *initialBaselineBoundedOutput {
	return &initialBaselineBoundedOutput{data: make([]byte, 0, min(limit, 4096)), limit: limit}
}

func (output *initialBaselineBoundedOutput) Write(data []byte) (int, error) {
	if output == nil || output.limit < 0 {
		return 0, errors.New("output unavailable")
	}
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

func (output *initialBaselineBoundedOutput) Truncated() bool {
	return output != nil && output.truncated
}
