//go:build linux

package releasepack

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildPackageUsesClosedToolsEnvironmentAndProvenance(t *testing.T) {
	t.Setenv("PATH", "/tmp/hostile-path")
	t.Setenv("GIT_DIR", "/tmp/hostile-git")
	t.Setenv("GOFLAGS", "-mod=vendor")
	t.Setenv("GOTOOLCHAIN", "evil")
	t.Setenv("NODE_OPTIONS", "--require=/tmp/hostile")
	t.Setenv("NPM_CONFIG_CACHE", "/tmp/hostile-npm")
	t.Setenv("LD_PRELOAD", "/tmp/hostile-loader")
	t.Setenv("HTTPS_PROXY", "http://hostile.invalid")
	fixture := newPackageFixture(t)
	repository := filepath.Join(fixture.root, "repository")
	if err := os.MkdirAll(filepath.Join(repository, "web"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(fixture.root, "scripts"), filepath.Join(repository, "scripts")); err != nil {
		t.Fatal(err)
	}
	runner := &recordingRunner{revision: strings.Repeat("b", 40), epoch: "1786516025", repository: repository}
	output := filepath.Join(fixture.root, "built-bundle")
	result, err := BuildPackage(context.Background(), runner, BuildRequest{
		Repository: repository, Version: "v2.4.6", SchemaMin: 17, SchemaMax: fixture.request.Spec.SchemaMax, KeyID: fixture.keyID, KeyFile: fixture.key, Output: output,
	})
	if err != nil {
		t.Fatalf("BuildPackage() error = %v", err)
	}
	if result.Revision != runner.revision || result.BundlePath != output {
		t.Fatalf("BuildPackage() result = %#v", result)
	}
	assertExactBundle(t, output, fixture.keyID, fixture.public)
	if len(runner.calls) != 13 {
		t.Fatalf("commands = %#v, want 13", runner.calls)
	}
	for _, call := range runner.calls {
		if !filepath.IsAbs(call.Path) || environmentValue(call.Env, "PATH") != "/usr/bin:/bin" {
			t.Fatalf("unclosed command = %#v", call)
		}
		for _, hostile := range []string{"GIT_DIR", "GOFLAGS", "GOTOOLCHAIN", "NODE_OPTIONS", "LD_PRELOAD", "HTTPS_PROXY"} {
			if environmentValue(call.Env, hostile) != "" {
				t.Fatalf("command inherited %s: %#v", hostile, call)
			}
		}
		if call.Timeout <= 0 || call.OutputLimit != outputLimit {
			t.Fatalf("command has no bounded execution: %#v", call)
		}
	}
	if !strings.Contains(strings.Join(runner.calls[0].Args, " "), "rev-parse --show-toplevel") || !strings.Contains(strings.Join(runner.calls[0].Args, " "), "-C "+repository) {
		t.Fatalf("Git did not prove exact top level: %#v", runner.calls[0])
	}
	treeCall := callByArg(t, runner.calls, "ls-tree", "-r", "-z", "--full-tree", runner.revision)
	batchCall := callByArg(t, runner.calls, "cat-file", "--batch")
	if !contains(treeCall.Args, "--no-replace-objects") || environmentValue(treeCall.Env, "GIT_CONFIG_NOSYSTEM") != "1" || len(batchCall.Stdin) == 0 {
		t.Fatalf("snapshot plumbing calls tree=%#v batch=%#v", treeCall, batchCall)
	}
	npmCalls := callsByArg(runner.calls, "ci", "run build")
	if len(npmCalls) != 2 || environmentValue(npmCalls[0].Env, "NPM_CONFIG_CACHE") != "" || !contains(npmCalls[0].Args, "--cache") {
		t.Fatalf("npm commands/environment = %#v", npmCalls)
	}
	if environmentValue(npmCalls[0].Env, "CARLINA_RELEASE_REVISION") != runner.revision ||
		environmentValue(npmCalls[1].Env, "CARLINA_RELEASE_REVISION") != runner.revision {
		t.Fatalf("npm release revision was not bound: %#v", npmCalls)
	}
	userConfig := argumentAfter(t, npmCalls[0].Args, "--userconfig")
	globalConfig := argumentAfter(t, npmCalls[0].Args, "--globalconfig")
	if userConfig == globalConfig || filepath.Dir(userConfig) != filepath.Dir(globalConfig) ||
		filepath.Base(userConfig) != "npm-user.conf" || filepath.Base(globalConfig) != "npm-global.conf" {
		t.Fatalf("npm config isolation user=%q global=%q", userConfig, globalConfig)
	}
	goCall := callByArg(t, runner.calls, "build", "./cmd/galleryd")
	ldflags := argumentAfter(t, goCall.Args, "-ldflags")
	wantFlags := "-s -w -X main.version=v2.4.6 -X main.commit=" + runner.revision + " -X main.sourceModified=false -X main.buildTime=2026-08-12T06:27:05Z"
	if ldflags != wantFlags || environmentValue(goCall.Env, "CGO_ENABLED") != "0" || environmentValue(goCall.Env, "GOOS") != "linux" || environmentValue(goCall.Env, "GOARCH") != "amd64" || environmentValue(goCall.Env, "GOWORK") != "off" {
		t.Fatalf("go invocation = %#v", goCall)
	}
}

func TestBuildPackageRejectsDirtyOrInvalidGitRevision(t *testing.T) {
	fixture := newPackageFixture(t)
	for _, test := range []struct {
		name     string
		dirty    bool
		revision string
	}{
		{name: "dirty", dirty: true, revision: strings.Repeat("a", 40)},
		{name: "short", revision: "abcdef"},
		{name: "uppercase", revision: strings.Repeat("A", 40)},
	} {
		t.Run(test.name, func(t *testing.T) {
			runner := &recordingRunner{dirty: test.dirty, revision: test.revision, epoch: "1786516025", repository: fixture.root}
			_, err := BuildPackage(context.Background(), runner, BuildRequest{
				Repository: fixture.root, Version: "v1.2.3", SchemaMin: 17, SchemaMax: fixture.request.Spec.SchemaMax, KeyID: fixture.keyID, KeyFile: fixture.key, Output: fixture.request.Output,
			})
			if !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("BuildPackage() error = %v, want invalid input", err)
			}
			for _, call := range runner.calls {
				if contains(call.Args, "build") || contains(call.Args, "ci") {
					t.Fatalf("invalid provenance ran build command %#v", call)
				}
			}
		})
	}
}

type recordingRunner struct {
	dirty      bool
	revision   string
	epoch      string
	repository string
	calls      []Command
	objects    map[string][]byte
	snapshot   []snapshotEntry
}

func (runner *recordingRunner) Run(_ context.Context, command Command) ([]byte, error) {
	runner.calls = append(runner.calls, Command{Dir: command.Dir, Env: append([]string(nil), command.Env...), Path: command.Path, Args: append([]string(nil), command.Args...), Stdin: append([]byte(nil), command.Stdin...), Timeout: command.Timeout, OutputLimit: command.OutputLimit})
	if contains(command.Args, "rev-parse") {
		if contains(command.Args, "--show-toplevel") {
			return []byte(runner.repository + "\n"), nil
		}
		return []byte(runner.revision + "\n"), nil
	}
	if contains(command.Args, "status") {
		if runner.dirty {
			return []byte(" M changed\n"), nil
		}
		return nil, nil
	}
	if contains(command.Args, "show") {
		return []byte(runner.epoch + "\n"), nil
	}
	if contains(command.Args, "ls-tree") {
		entries, err := runner.snapshotEntries()
		if err != nil {
			return nil, err
		}
		var tree bytes.Buffer
		for _, entry := range entries {
			gitMode := "100644"
			if entry.mode == executableFileMode {
				gitMode = "100755"
			}
			_, _ = fmt.Fprintf(&tree, "%s blob %s\t%s\x00", gitMode, entry.object, entry.path)
		}
		return tree.Bytes(), nil
	}
	if strings.HasSuffix(strings.Join(command.Args, " "), "run build") {
		if err := os.MkdirAll(filepath.Join(command.Dir, "build", "assets"), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(command.Dir, "build", "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
			return nil, err
		}
		return nil, os.WriteFile(filepath.Join(command.Dir, "build", "assets", "app.js"), []byte("console.log('release')\n"), 0o644)
	}
	if len(command.Args) != 0 && command.Args[0] == "build" {
		output := argumentAfter(nil, command.Args, "-o")
		if output == "" {
			return nil, errors.New("missing output")
		}
		return nil, os.WriteFile(output, []byte("galleryd executable\n"), 0o755)
	}
	return nil, nil
}

func (runner *recordingRunner) RunStream(_ context.Context, command Command, consume func(io.Reader) error) error {
	runner.calls = append(runner.calls, Command{Dir: command.Dir, Env: append([]string(nil), command.Env...), Path: command.Path, Args: append([]string(nil), command.Args...), Stdin: append([]byte(nil), command.Stdin...), Timeout: command.Timeout, OutputLimit: command.OutputLimit})
	if consume == nil || !contains(command.Args, "cat-file") || !contains(command.Args, "--batch") {
		return errors.New("invalid blob request")
	}
	_, _ = runner.snapshotEntries()
	var stream bytes.Buffer
	for _, object := range strings.Fields(string(command.Stdin)) {
		contents, ok := runner.objects[object]
		if !ok {
			return errors.New("unknown blob")
		}
		_, _ = fmt.Fprintf(&stream, "%s blob %d\n", object, len(contents))
		_, _ = stream.Write(contents)
		_ = stream.WriteByte('\n')
	}
	return consume(bytes.NewReader(stream.Bytes()))
}

func (runner *recordingRunner) snapshotEntries() ([]snapshotEntry, error) {
	if runner.snapshot != nil {
		return append([]snapshotEntry(nil), runner.snapshot...), nil
	}
	runner.objects = make(map[string][]byte)
	add := func(index int, path string, mode uint32, contents []byte) snapshotEntry {
		object := fmt.Sprintf("%040x", index)
		runner.objects[object] = append([]byte(nil), contents...)
		return snapshotEntry{path: path, object: object, mode: mode}
	}
	entries := []snapshotEntry{
		add(1, "web/package.json", dataFileMode, []byte("{}\n")),
		add(2, "internal/mapruntime/stylespec/LICENSE.txt", dataFileMode, []byte("MapLibre style validator license notice\n")),
	}
	for index, script := range requiredScripts {
		contents, err := os.ReadFile(filepath.Join(runner.repository, "scripts", script.name))
		if err != nil {
			return nil, err
		}
		entries = append(entries, add(index+3, "scripts/"+script.name, script.mode, contents))
	}
	runner.snapshot = append([]snapshotEntry(nil), entries...)
	return entries, nil
}

func callsByArg(calls []Command, values ...string) []Command {
	result := make([]Command, 0, len(values))
	for _, call := range calls {
		for _, value := range values {
			if len(call.Args) != 0 && call.Args[len(call.Args)-1] == value || strings.HasSuffix(strings.Join(call.Args, " "), value) {
				result = append(result, call)
			}
		}
	}
	return result
}

func callByArg(t *testing.T, calls []Command, values ...string) Command {
	t.Helper()
	for _, call := range calls {
		matches := true
		for _, value := range values {
			if !contains(call.Args, value) {
				matches = false
				break
			}
		}
		if matches {
			return call
		}
	}
	t.Fatalf("no call includes %v: %#v", values, calls)
	return Command{}
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func argumentAfter(t *testing.T, values []string, name string) string {
	for index, value := range values {
		if value == name && index+1 < len(values) {
			return values[index+1]
		}
	}
	if t != nil {
		t.Fatalf("missing %s in %v", name, values)
	}
	return ""
}

func environmentValue(values []string, name string) string {
	prefix := name + "="
	for _, value := range values {
		if strings.HasPrefix(value, prefix) {
			return strings.TrimPrefix(value, prefix)
		}
	}
	return ""
}
