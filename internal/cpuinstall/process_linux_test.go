//go:build linux

package cpuinstall

import (
	"bytes"
	"context"
	"os"
	"slices"
	"testing"
	"time"
)

func TestCPUInstallProcessHelper(t *testing.T) {
	j := slices.Index(os.Args, "--cpuinstall-helper")
	if j < 0 {
		return
	}
	switch os.Args[j+1] {
	case "output":
		_, _ = os.Stdout.Write(bytes.Repeat([]byte("x"), commandOutputLimit+1))
		os.Exit(0)
	case "sleep":
		for {
			time.Sleep(time.Second)
		}
	case "environment":
		if os.Getenv("HOME") != "/nonexistent" || os.Getenv("CPUINSTALL_SECRET_TEST") != "" {
			os.Exit(2)
		}
		_, _ = os.Stdout.Write([]byte("safe"))
		os.Exit(0)
	default:
		os.Exit(2)
	}
}
func TestCommandCapsCancellationAndEnvironment(t *testing.T) {
	executable, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	c := func(mode string) command {
		// Race-instrumented helpers pause for one second on normal exit.
		// The cancellation case below retains its separate, short deadline.
		return command{executable, []string{"-test.run=^TestCPUInstallProcessHelper$", "--", "--cpuinstall-helper", mode}, 5 * time.Second}
	}
	if _, e = runCommand(context.Background(), c("output")); e != ErrCommand {
		t.Fatal("output cap not enforced", e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	if _, e = runCommand(ctx, c("sleep")); e != ErrCanceled {
		t.Fatal("command not canceled", e)
	}
	t.Setenv("CPUINSTALL_SECRET_TEST", "must not reach child")
	b, e := runCommand(context.Background(), c("environment"))
	if e != nil || string(b) != "safe" {
		t.Fatalf("command environment probe failed: %v (response bytes: %d)", e, len(b))
	}
}
