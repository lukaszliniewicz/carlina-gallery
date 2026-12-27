package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

func TestStartCreatesOneCredentialKey(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	path := filepath.Join(directory, "credential.key")
	created, err := createCredentialKey(path)
	if err != nil || !created {
		t.Fatalf("created %t: %v", created, err)
	}
	first, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := identity.LoadCredentialCipher(path, "primary"); err != nil {
		t.Fatalf("the gallery cannot use its own key: %v", err)
	}
	created, err = createCredentialKey(path)
	second, readErr := os.ReadFile(path)
	if err != nil || created || readErr != nil || !bytes.Equal(first, second) {
		t.Fatalf("a second start replaced the key: created %t, %v, %v", created, err, readErr)
	}
	entries, err := os.ReadDir(directory)
	if err != nil || len(entries) != 1 {
		t.Fatalf("left %d files, %v", len(entries), err)
	}
}

func TestStartsAtTheSameTimeShareOneKey(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "credential.key")
	var created atomic.Int32
	var starts sync.WaitGroup
	for range 20 {
		starts.Go(func() {
			first, err := createCredentialKey(path)
			if err != nil {
				t.Error(err)
			}
			if first {
				created.Add(1)
			}
		})
	}
	starts.Wait()
	if created.Load() != 1 {
		t.Fatalf("%d starts believe that they created the key", created.Load())
	}
}

func TestEachProcessHasItsOwnMetricsAddress(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{"127.0.0.1:9400": true}
	processes, err := workerProcesses("127.0.0.1:9400")
	if err != nil {
		t.Fatal(err)
	}
	for _, process := range processes {
		index := slices.Index(process.args, "--observability-address")
		if index < 0 || seen[process.args[index+1]] {
			t.Errorf("%s: %v", process.name, process.args)
			continue
		}
		seen[process.args[index+1]] = true
	}
	processes, err = workerProcesses("")
	if err != nil || slices.Contains(processes[0].args, "--observability-address") {
		t.Errorf("without metrics: %v, %v", processes, err)
	}
	if _, err := workerProcesses("127.0.0.1:65535"); err == nil {
		t.Error("accepted an address without room for the workers")
	}
}

func TestHealthAsksWhereTheServerListens(t *testing.T) {
	t.Parallel()
	for listen, want := range map[string]string{
		":8088": "127.0.0.1:8088", "0.0.0.0:8088": "127.0.0.1:8088", "[::]:8088": "127.0.0.1:8088",
		"[::1]:8088": "[::1]:8088", "192.168.1.5:80": "192.168.1.5:80",
	} {
		if got, err := healthAddress(listen); err != nil || got != want {
			t.Errorf("%s: %s, %v, want %s", listen, got, err, want)
		}
	}
}

func TestStartPreparesTheDataFolder(t *testing.T) {
	t.Parallel()
	data := filepath.Join(t.TempDir(), "data")
	cfg := config.Config{
		DerivativeDirectory: filepath.Join(data, "previews"), ManagedOriginalDirectory: filepath.Join(data, "originals"),
		BrowserUploadSpoolDirectory: filepath.Join(data, "uploads"), CredentialKeyFile: filepath.Join(data, "credential.key"),
	}
	if err := prepareDataDirectories(cfg); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"previews", "originals", "uploads"} {
		if entries, err := os.ReadDir(filepath.Join(data, name)); err != nil || len(entries) != 0 {
			t.Fatalf("%s: %d entries, %v", name, len(entries), err)
		}
	}
	if os.Getuid() == 0 {
		t.Skip("root may write anywhere")
	}
	if err := os.Chmod(filepath.Join(data, "originals"), 0o500); err != nil {
		t.Fatal(err)
	}
	if err := prepareDataDirectories(cfg); err == nil || !strings.Contains(err.Error(), "change the owner") {
		t.Fatalf("a read-only folder: %v", err)
	}
}

type lockedBuffer struct {
	mutex  sync.Mutex
	buffer bytes.Buffer
}

func (buffer *lockedBuffer) Write(data []byte) (int, error) {
	buffer.mutex.Lock()
	defer buffer.mutex.Unlock()
	return buffer.buffer.Write(data)
}

func (buffer *lockedBuffer) String() string {
	buffer.mutex.Lock()
	defer buffer.mutex.Unlock()
	return buffer.buffer.String()
}

func testSupervisor(output *lockedBuffer) supervisor {
	return supervisor{executable: "/bin/sh", stdout: output, stderr: output,
		logger:       slog.New(slog.NewTextHandler(output, nil)),
		restartFirst: 10 * time.Millisecond, restartLast: 40 * time.Millisecond, stopTimeout: 5 * time.Second}
}

func TestStartRestartsWorkersAndStopsEverythingPolitely(t *testing.T) {
	t.Parallel()
	output := &lockedBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	politely := func(name string) []string {
		return []string{"-c", "trap 'echo " + name + " said goodbye; exit 0' TERM; echo " + name + " runs; while :; do sleep 0.05; done"}
	}
	go func() {
		done <- testSupervisor(output).run(ctx, politely("server"), []workerProcess{
			{name: "steady", args: politely("worker")},
			{name: "crashing", args: []string{"-c", "echo crashed; exit 3"}},
		})
	}()
	deadline := time.Now().Add(20 * time.Second)
	for strings.Count(output.String(), "crashed\n") < 3 || !strings.Contains(output.String(), "server runs") ||
		!strings.Contains(output.String(), "worker runs") {
		if time.Now().After(deadline) {
			t.Fatalf("output: %s", output.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("a requested stop is not an error: %v", err)
	}
	for _, name := range []string{"server", "worker"} {
		if !strings.Contains(output.String(), name+" said goodbye") {
			t.Errorf("%s was not stopped politely: %s", name, output.String())
		}
	}
}

func TestStartEndsWhenTheServerEnds(t *testing.T) {
	t.Parallel()
	output := &lockedBuffer{}
	err := testSupervisor(output).run(context.Background(), []string{"-c", "exit 4"}, []workerProcess{
		{name: "steady", args: []string{"-c", "while :; do sleep 0.05; done"}},
	})
	if err == nil || !strings.Contains(err.Error(), "exit status 4") {
		t.Fatalf("error: %v", err)
	}
}
