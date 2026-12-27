package media

import (
	"context"
	"reflect"
	"testing"
)

type recordedMediaCommand struct {
	name string
	args []string
}

type recordingMediaCommandRunner struct {
	calls []recordedMediaCommand
}

func (runner *recordingMediaCommandRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	runner.calls = append(runner.calls, recordedMediaCommand{name: name, args: append([]string(nil), args...)})
	return []byte("ok"), nil
}

type recordingDeepZoomCommandRunner struct {
	workingDirectory string
	command          recordedMediaCommand
}

func (runner *recordingDeepZoomCommandRunner) RunDeepZoom(
	_ context.Context,
	workingDirectory string,
	name string,
	args ...string,
) ([]byte, error) {
	runner.workingDirectory = workingDirectory
	runner.command = recordedMediaCommand{name: name, args: append([]string(nil), args...)}
	return []byte("ok"), nil
}

func TestVIPSConcurrencyRunnerBindsOnlyExactVIPSCommand(t *testing.T) {
	t.Parallel()
	base := &recordingMediaCommandRunner{}
	bound, err := bindVIPSConcurrency(base, "/qualified/carlina-vips", 3)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bound.Run(context.Background(), "/qualified/carlina-vips", "thumbnail", "input", "output", "320"); err != nil {
		t.Fatal(err)
	}
	if _, err := bound.Run(context.Background(), "/qualified/carlina-vipsheader", "-f", "width", "input"); err != nil {
		t.Fatal(err)
	}
	want := []recordedMediaCommand{
		{name: "/qualified/carlina-vips", args: []string{"--vips-concurrency=3", "thumbnail", "input", "output", "320"}},
		{name: "/qualified/carlina-vipsheader", args: []string{"-f", "width", "input"}},
	}
	if !reflect.DeepEqual(base.calls, want) {
		t.Fatalf("calls = %#v, want %#v", base.calls, want)
	}
}

func TestVIPSConcurrencyRunnerRejectsOutsideClosedBound(t *testing.T) {
	t.Parallel()
	for _, value := range []int{0, 65} {
		if _, err := bindVIPSConcurrency(&recordingMediaCommandRunner{}, "vips", value); err == nil {
			t.Fatalf("concurrency %d was accepted", value)
		}
	}
}

func TestDeepZoomRunnerUsesSameVIPSConcurrency(t *testing.T) {
	t.Parallel()
	base := &recordingDeepZoomCommandRunner{}
	runner := vipsConcurrencyDeepZoomCommandRunner{
		runner: base, vipsCommand: "/qualified/carlina-vips", concurrency: 2,
	}
	if _, err := runner.RunDeepZoom(context.Background(), "/private/work", "/qualified/carlina-vips", "dzsave", "input", "output"); err != nil {
		t.Fatal(err)
	}
	want := recordedMediaCommand{name: "/qualified/carlina-vips", args: []string{"--vips-concurrency=2", "dzsave", "input", "output"}}
	if base.workingDirectory != "/private/work" || !reflect.DeepEqual(base.command, want) {
		t.Fatalf("working directory = %q, command = %#v, want /private/work and %#v", base.workingDirectory, base.command, want)
	}
}
