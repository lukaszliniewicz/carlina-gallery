//go:build linux

package setupapply

import (
	"context"
	"errors"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimecontract"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

func TestInitialBaselineSystemctlArgsAreClosedAndIncludeSource(t *testing.T) {
	units := []string{
		runtimecontract.APIUnitName,
		runtimecontract.SourceWorkerUnitName,
		runtimecontract.MediaWorkerUnitName,
		runtimecontract.CredentialWorkerUnitName,
	}
	for _, test := range []struct {
		action initialBaselineLifecycleAction
		want   []string
	}{
		{initialBaselineLifecycleStop, append([]string{"--no-pager", "stop"}, units...)},
		{initialBaselineLifecycleDisable, append([]string{"--no-pager", "disable"}, units...)},
		{initialBaselineLifecycleDaemonReload, []string{"--no-pager", "daemon-reload"}},
		{initialBaselineLifecycleEnable, append([]string{"--no-pager", "enable"}, units...)},
		{initialBaselineLifecycleStart, append([]string{"--no-pager", "start"}, units...)},
	} {
		got, ok := initialBaselineSystemctlArgs(test.action)
		if !ok || !reflect.DeepEqual(got, test.want) {
			t.Fatalf("initialBaselineSystemctlArgs(%d) = %#v, %v; want %#v", test.action, got, ok, test.want)
		}
	}
	if got, ok := initialBaselineSystemctlArgs(initialBaselineLifecycleAction(99)); ok || got != nil {
		t.Fatalf("unknown action args = %#v, %v", got, ok)
	}
}

func TestRunInitialBaselineSystemctlFixedProcessContract(t *testing.T) {
	for _, action := range []initialBaselineLifecycleAction{
		initialBaselineLifecycleStop,
		initialBaselineLifecycleDisable,
		initialBaselineLifecycleDaemonReload,
		initialBaselineLifecycleEnable,
		initialBaselineLifecycleStart,
	} {
		t.Run(lifecycleActionName(action), func(t *testing.T) {
			called := false
			err := runInitialBaselineSystemctl(context.Background(), action, 2*time.Second, func(ctx context.Context, command *exec.Cmd) error {
				called = true
				if command.Path != initialBaselineSystemctlCommand {
					t.Fatalf("command path = %q", command.Path)
				}
				want, _ := initialBaselineSystemctlArgs(action)
				if !reflect.DeepEqual(command.Args, append([]string{initialBaselineSystemctlCommand}, want...)) {
					t.Fatalf("command args = %#v, want %#v", command.Args, append([]string{initialBaselineSystemctlCommand}, want...))
				}
				if command.Dir != "/" || !reflect.DeepEqual(command.Env, []string{"LC_ALL=C", "LANG=C"}) {
					t.Fatalf("command dir/env = %q %#v", command.Dir, command.Env)
				}
				deadline, found := ctx.Deadline()
				if !found || time.Until(deadline) <= 0 || time.Until(deadline) > 2*time.Second {
					t.Fatalf("command context deadline = %v, %v", deadline, found)
				}
				return nil
			})
			if err != nil || !called {
				t.Fatalf("runInitialBaselineSystemctl() = %v, called=%v", err, called)
			}
		})
	}
}

func TestRunInitialBaselineSystemctlRedactsFailuresAndBoundsOutput(t *testing.T) {
	private := errors.New("private systemctl failure /etc/carlina")
	if err := runInitialBaselineSystemctl(context.Background(), initialBaselineLifecycleStart, time.Second, func(_ context.Context, _ *exec.Cmd) error {
		return private
	}); !errors.Is(err, ErrUnavailable) || strings.Contains(err.Error(), "private") {
		t.Fatalf("nonzero result = %v", err)
	}
	for _, stream := range []string{"stdout", "stderr"} {
		t.Run(stream, func(t *testing.T) {
			err := runInitialBaselineSystemctl(context.Background(), initialBaselineLifecycleStart, time.Second, func(_ context.Context, command *exec.Cmd) error {
				writer := command.Stdout
				if stream == "stderr" {
					writer = command.Stderr
				}
				_, writeErr := writer.Write([]byte(strings.Repeat("x", maxInitialBaselineCommandOutput+1)))
				return writeErr
			})
			if !errors.Is(err, ErrUnavailable) {
				t.Fatalf("oversized %s result = %v", stream, err)
			}
		})
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	called := false
	if err := runInitialBaselineSystemctl(canceled, initialBaselineLifecycleStart, time.Second, func(context.Context, *exec.Cmd) error {
		called = true
		return nil
	}); !errors.Is(err, ErrUnavailable) || called {
		t.Fatalf("canceled result called=%v err=%v", called, err)
	}
}

func TestInitialBaselineServiceLifecycleIsRootGatedAndRetryable(t *testing.T) {
	var actions []initialBaselineLifecycleAction
	controller := newInitialBaselineServiceLifecycleForConfig(initialBaselineServiceLifecycle{
		requireRoot: true,
		isRoot:      func() bool { return true },
		run: func(_ context.Context, action initialBaselineLifecycleAction) error {
			actions = append(actions, action)
			return nil
		},
	})
	for _, call := range []func(context.Context, setup.InstallationDocument) (InitialBaselineServiceLifecycleResult, error){
		controller.StopInitialBaseline,
		controller.DisableInitialBaseline,
		controller.DaemonReloadInitialBaseline,
		controller.EnableInitialBaseline,
		controller.StartInitialBaseline,
		controller.StopInitialBaseline,
		controller.DisableInitialBaseline,
		controller.DaemonReloadInitialBaseline,
		controller.EnableInitialBaseline,
		controller.StartInitialBaseline,
	} {
		result, err := call(context.Background(), initialApplyTestPlan(t).Authority.Installation)
		if err != nil || result.Status != InitialBaselineServiceLifecycleStatusCompleted {
			t.Fatalf("lifecycle call = %#v, %v", result, err)
		}
	}
	want := []initialBaselineLifecycleAction{
		initialBaselineLifecycleStop, initialBaselineLifecycleDisable, initialBaselineLifecycleDaemonReload, initialBaselineLifecycleEnable, initialBaselineLifecycleStart,
		initialBaselineLifecycleStop, initialBaselineLifecycleDisable, initialBaselineLifecycleDaemonReload, initialBaselineLifecycleEnable, initialBaselineLifecycleStart,
	}
	if !reflect.DeepEqual(actions, want) {
		t.Fatalf("actions = %#v, want %#v", actions, want)
	}

	called := false
	unprivileged := newInitialBaselineServiceLifecycleForConfig(initialBaselineServiceLifecycle{
		requireRoot: true,
		isRoot:      func() bool { return false },
		run: func(context.Context, initialBaselineLifecycleAction) error {
			called = true
			return nil
		},
	})
	if result, err := unprivileged.StartInitialBaseline(context.Background(), initialApplyTestPlan(t).Authority.Installation); result != (InitialBaselineServiceLifecycleResult{}) || !errors.Is(err, ErrUnavailable) || called {
		t.Fatalf("unprivileged result = %#v, %v, called=%v", result, err, called)
	}
}

func lifecycleActionName(action initialBaselineLifecycleAction) string {
	switch action {
	case initialBaselineLifecycleStop:
		return "stop"
	case initialBaselineLifecycleDisable:
		return "disable"
	case initialBaselineLifecycleDaemonReload:
		return "daemon_reload"
	case initialBaselineLifecycleEnable:
		return "enable"
	case initialBaselineLifecycleStart:
		return "start"
	default:
		return "unknown"
	}
}
