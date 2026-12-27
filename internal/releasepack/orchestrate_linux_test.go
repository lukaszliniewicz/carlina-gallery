//go:build linux

package releasepack

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestExecRunnerCapsOutputCancelsAndRedacts(t *testing.T) {
	runner := ExecRunner{}
	secret := "release-private-secret"
	_, err := runner.Run(context.Background(), Command{Dir: "/", Env: []string{"PATH=/usr/bin:/bin"}, Path: "/usr/bin/yes", Args: []string{secret}, Timeout: time.Second, OutputLimit: 128})
	if !errors.Is(err, ErrCommand) || strings.Contains(err.Error(), secret) {
		t.Fatalf("capped command error=%v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err = runner.Run(ctx, Command{Dir: "/", Env: []string{"PATH=/usr/bin:/bin"}, Path: "/bin/sh", Args: []string{"-c", "sleep 5"}, Timeout: time.Second, OutputLimit: outputLimit})
	if !errors.Is(err, ErrCommand) || time.Since(started) > time.Second {
		t.Fatalf("cancelled command error=%v elapsed=%s", err, time.Since(started))
	}
}

func TestSnapshotHeadExcludesIgnoredFilesAndParentGoWork(t *testing.T) {
	root := t.TempDir()
	repository := filepath.Join(root, "repository")
	if err := os.Mkdir(repository, 0o755); err != nil {
		t.Fatal(err)
	}
	writeSnapshotFixture(t, filepath.Join(repository, "go.mod"), "module snapshot.fixture\n\ngo 1.23\n")
	mainContents := "package main\nconst format = \"$Format:%H$\"\nfunc main() {}\n"
	writeSnapshotFixture(t, filepath.Join(repository, "main.go"), mainContents)
	writeSnapshotFixture(t, filepath.Join(repository, "tracked.cfg"), "committed=true\n")
	writeSnapshotFixture(t, filepath.Join(repository, ".gitignore"), "ignored.go\nlocal.cfg\n")
	writeSnapshotFixture(t, filepath.Join(repository, "ignored.go"), "package main\nvar ignored = true\n")
	writeSnapshotFixture(t, filepath.Join(repository, "local.cfg"), "local=true\n")
	writeSnapshotFixture(t, filepath.Join(root, "go.work"), "go 1.999\nuse ./repository\n")
	attributes := filepath.Join(root, "hostile-attributes")
	writeSnapshotFixture(t, attributes, "main.go export-ignore\n")
	runSnapshotGit(t, repository, "init")
	runSnapshotGit(t, repository, "config", "user.email", "snapshot@example.invalid")
	runSnapshotGit(t, repository, "config", "user.name", "Snapshot Test")
	runSnapshotGit(t, repository, "add", ".")
	runSnapshotGit(t, repository, "commit", "-m", "snapshot")
	runSnapshotGit(t, repository, "config", "core.attributesfile", attributes)
	writeSnapshotFixture(t, filepath.Join(repository, ".git", "info", "attributes"), "main.go export-ignore export-subst\n")
	revision := strings.TrimSpace(runSnapshotGit(t, repository, "rev-parse", "HEAD"))
	writeSnapshotFixture(t, filepath.Join(repository, "tracked.cfg"), "mutable=true\n")
	tools, err := resolveToolchain()
	if err != nil {
		t.Fatal(err)
	}
	workspace, cleanup, err := createBuildWorkspace()
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	snapshot, err := snapshotHead(context.Background(), ExecRunner{}, tools, repository, workspace, revision)
	if err != nil {
		t.Fatalf("snapshotHead() error = %v", err)
	}
	contents, err := os.ReadFile(filepath.Join(snapshot, "tracked.cfg"))
	if err != nil || string(contents) != "committed=true\n" {
		t.Fatalf("snapshot tracked contents=%q err=%v", contents, err)
	}
	mainSnapshot, err := os.ReadFile(filepath.Join(snapshot, "main.go"))
	if err != nil || string(mainSnapshot) != mainContents {
		t.Fatalf("local/info attributes altered committed raw blob=%q err=%v", mainSnapshot, err)
	}
	for _, name := range []string{"ignored.go", "local.cfg", "go.work"} {
		if _, err := os.Lstat(filepath.Join(snapshot, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("snapshot unexpectedly contains %s: %v", name, err)
		}
	}
	result, err := (ExecRunner{}).Run(context.Background(), Command{
		Dir: snapshot, Env: cleanEnvironment(time.Unix(0, 0).UTC(), workspace, true), Path: tools.go_,
		Args: []string{"env", "GOWORK"}, Timeout: goDeadline, OutputLimit: outputLimit,
	})
	if err != nil || string(result) != "off\n" {
		t.Fatalf("snapshot Go workspace=%q err=%v", result, err)
	}
}

func TestParseSnapshotTreeRejectsUnsafeEntries(t *testing.T) {
	object := strings.Repeat("a", 40)
	for _, tree := range []string{
		"120000 blob " + object + "\tlink\x00",
		"160000 commit " + object + "\tsubmodule\x00",
		"100644 blob " + object + "\t../escape\x00",
		"100644 blob " + object + "\t" + strings.Repeat("deep/", maximumSnapshotPathDepth) + "file\x00",
	} {
		if _, err := parseSnapshotTree([]byte(tree)); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("parseSnapshotTree(%q) error=%v", tree, err)
		}
	}
}

func writeSnapshotFixture(t *testing.T, name, contents string) {
	t.Helper()
	if err := os.WriteFile(name, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}

func runSnapshotGit(t *testing.T, repository string, arguments ...string) string {
	t.Helper()
	command := exec.Command("/usr/bin/git", append([]string{"-C", repository}, arguments...)...)
	command.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C", "LANG=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", arguments, err, output)
	}
	return string(output)
}
