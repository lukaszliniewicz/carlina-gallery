package media

import (
	"context"
	"fmt"
	"strconv"
)

const (
	defaultVIPSConcurrency = 1
	maximumVIPSConcurrency = 64
)

func validVIPSConcurrency(value int) bool {
	return value >= 1 && value <= maximumVIPSConcurrency
}

func vipsConcurrencyArgument(value int) string {
	return "--vips-concurrency=" + strconv.Itoa(value)
}

// vipsConcurrencyCommandRunner adds one sealed global libvips option only to
// the exact configured vips executable. Sibling helpers such as vipsheader and
// the LibRaw capability probe retain their own argument contracts.
type vipsConcurrencyCommandRunner struct {
	runner      commandRunner
	vipsCommand string
	concurrency int
}

func (runner vipsConcurrencyCommandRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if name == runner.vipsCommand {
		args = append([]string{vipsConcurrencyArgument(runner.concurrency)}, args...)
	}
	return runner.runner.Run(ctx, name, args...)
}

func (runner vipsConcurrencyCommandRunner) RunWithChildCPU(ctx context.Context, name string, args ...string) ([]byte, childCommandMeasurement, error) {
	measured, ok := runner.runner.(childCPUCommandRunner)
	if !ok {
		output, err := runner.Run(ctx, name, args...)
		return output, childCommandMeasurement{}, err
	}
	if name == runner.vipsCommand {
		args = append([]string{vipsConcurrencyArgument(runner.concurrency)}, args...)
	}
	return measured.RunWithChildCPU(ctx, name, args...)
}

func bindVIPSConcurrency(runner commandRunner, command string, concurrency int) (commandRunner, error) {
	if runner == nil {
		return nil, fmt.Errorf("media command runner is required")
	}
	if !validVIPSConcurrency(concurrency) {
		return nil, fmt.Errorf("libvips concurrency must be between 1 and %d", maximumVIPSConcurrency)
	}
	return vipsConcurrencyCommandRunner{runner: runner, vipsCommand: command, concurrency: concurrency}, nil
}

type vipsConcurrencyDeepZoomCommandRunner struct {
	runner      deepZoomCommandRunner
	vipsCommand string
	concurrency int
}

func (runner vipsConcurrencyDeepZoomCommandRunner) RunDeepZoom(
	ctx context.Context,
	workingDirectory string,
	commandPath string,
	args ...string,
) ([]byte, error) {
	if commandPath == runner.vipsCommand {
		args = append([]string{vipsConcurrencyArgument(runner.concurrency)}, args...)
	}
	return runner.runner.RunDeepZoom(ctx, workingDirectory, commandPath, args...)
}
