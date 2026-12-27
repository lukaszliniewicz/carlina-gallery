// Package stylespec executes the exact checked-in MapLibre style-spec
// validator. It deliberately exposes only a boolean result for a bounded raw
// JSON document; Go code keeps all resource and product policy decisions.
package stylespec

import (
	"context"
	_ "embed"
	"errors"
	"time"

	"github.com/dop251/goja"
)

const executionDeadline = 2 * time.Second

var errUnavailable = errors.New("embedded MapLibre style validator is unavailable")

//go:embed style_validator.js
var artifact string

// Validator has one trusted compiled program and permits at most two separate
// VMs to execute it at a time. A Runtime is intentionally never shared.
type Validator struct {
	program  *goja.Program
	slots    chan struct{}
	deadline time.Duration
}

// New compiles the trusted embedded artifact once. A compile failure is an
// installation/build error, not a content-validation result.
func New() (*Validator, error) {
	program, err := goja.Compile("maplibre-style-validator.js", artifact, false)
	if err != nil {
		return nil, errUnavailable
	}
	return newForProgram(program, make(chan struct{}, 2), executionDeadline), nil
}

func newForProgram(program *goja.Program, slots chan struct{}, deadline time.Duration) *Validator {
	return &Validator{program: program, slots: slots, deadline: deadline}
}

// Validate runs the official JS validator in a fresh VM. It never supplies
// host I/O, network, require/module resolution, or a Go object to JavaScript.
// The caller owns the pre-execution JSON bounds and treats non-context errors
// as closed content failures.
func (validator *Validator) Validate(ctx context.Context, rawJSON string) (bool, error) {
	if ctx == nil || validator == nil || validator.program == nil || validator.slots == nil || validator.deadline <= 0 {
		return false, errUnavailable
	}
	select {
	case validator.slots <- struct{}{}:
		defer func() { <-validator.slots }()
	case <-ctx.Done():
		return false, ctx.Err()
	}

	runtime := goja.New()
	stop := make(chan struct{})
	stopped := make(chan struct{})
	defer func() {
		close(stop)
		<-stopped
	}()
	go func() {
		defer close(stopped)
		timer := time.NewTimer(validator.deadline)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			runtime.Interrupt(context.Canceled)
		case <-timer.C:
			runtime.Interrupt(context.DeadlineExceeded)
		case <-stop:
		}
	}()

	if _, err := runtime.RunProgram(validator.program); err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, errUnavailable
	}
	value := runtime.Get("carlinaValidateMapLibreStyle")
	function, ok := goja.AssertFunction(value)
	if !ok {
		return false, errUnavailable
	}
	result, err := function(goja.Undefined(), runtime.ToValue(rawJSON))
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, errUnavailable
	}
	valid, ok := result.Export().(bool)
	if !ok {
		return false, errUnavailable
	}
	return valid, nil
}
