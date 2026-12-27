package storage

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func requireMutationGuard(t *testing.T) {
	t.Helper()
	if !mutationGuardSupported {
		t.Skip("platform does not support process-safe reclamation")
	}
}

func TestReclamationGuardReleasesAndRetainsAfterCancellation(t *testing.T) {
	requireMutationGuard(t)
	for _, outcome := range []string{"return", "error", "panic"} {
		t.Run(outcome, func(t *testing.T) {
			store := newPairTestStore(t)
			other, err := NewLocalStore(store.backendKey, store.root)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			effectErr := errors.New("effect failed")
			var result error
			func() {
				defer func() {
					if value := recover(); (outcome == "panic" && value != "effect panic") || (outcome != "panic" && value != nil) {
						t.Fatalf("unexpected panic: %v", value)
					}
				}()
				result = store.WithReclamationGuard(ctx, func() error {
					cancel()
					// Loss of caller authority must not release a physical-effect lock.
					probeMutationGuardBusy(t, other, false)
					probeMutationGuardBusy(t, other, true)
					if outcome == "panic" {
						panic("effect panic")
					}
					if outcome == "error" {
						return effectErr
					}
					return nil
				})
			}()
			if outcome == "error" && !errors.Is(result, effectErr) {
				t.Fatalf("callback error lost: %v", result)
			}
			if outcome == "return" && result != nil {
				t.Fatal(result)
			}
			ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := other.WithReclamationGuard(ctx, func() error { return nil }); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func probeMutationGuardBusy(t *testing.T, store *LocalStore, exclusive bool) {
	t.Helper()
	file, err := openMutationGuard(filepath.Join(store.root, mutationGuardName))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	acquired, err := tryMutationGuard(file, exclusive)
	if acquired {
		unlockMutationGuard(file)
	}
	if err != nil || acquired {
		t.Fatalf("guard exclusion absent: acquired=%v err=%v", acquired, err)
	}
}

func TestReclamationGuardIndependentProcessBlocksCommits(t *testing.T) {
	requireMutationGuard(t)
	for _, mode := range []string{"single", "pair"} {
		t.Run(mode, func(t *testing.T) {
			store := newPairTestStore(t)
			var child *mutationGuardChild
			if err := store.WithReclamationGuard(context.Background(), func() error {
				child = startMutationGuardChild(t, store, mode)
				child.expect(t, "BLOCKED")
				for _, key := range []string{"guard-test/one", "guard-test/two"} {
					if _, err := store.Stat(context.Background(), key); !errors.Is(err, ErrObjectNotFound) {
						t.Fatalf("waiting commit mutated destination: %v", err)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			child.send(t, "CONTINUE")
			child.expect(t, "COMMITTED")
			child.wait(t)
			if _, err := store.Stat(context.Background(), "guard-test/one"); err != nil {
				t.Fatal(err)
			}
			if mode == "pair" {
				if _, err := store.Stat(context.Background(), "guard-test/two"); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestReclamationGuardSharedCommitsAndProcessTermination(t *testing.T) {
	requireMutationGuard(t)
	for _, mode := range []string{"shared", "exclusive"} {
		t.Run(mode, func(t *testing.T) {
			store := newPairTestStore(t)
			child := startMutationGuardChild(t, store, mode)
			child.expect(t, "HELD")
			if mode == "shared" {
				// An independent process's SH lock must allow both publication paths.
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				stage := stageBytes(t, store, []byte("single concurrent writer"))
				if _, err := store.Commit(ctx, stage, "concurrent/one"); err != nil {
					t.Fatal(err)
				}
				stages, keys := stagePairTestInputs(t, store)
				if _, err := store.CommitPair(ctx, stages, keys); err != nil {
					t.Fatal(err)
				}
			}
			probeMutationGuardBusy(t, store, true)
			if mode == "exclusive" {
				probeMutationGuardBusy(t, store, false)
			}
			if err := child.cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			if err := child.cmd.Wait(); err == nil {
				t.Fatal("killed helper unexpectedly succeeded")
			}
			child.waited = true
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := store.WithReclamationGuard(ctx, func() error { return nil }); err != nil {
				t.Fatal(err)
			}
			stage := stageBytes(t, store, []byte("publication after process termination"))
			if _, err := store.Commit(ctx, stage, "after/termination"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestReclamationGuardPairRetainsThroughBarriersAndConsumption(t *testing.T) {
	requireMutationGuard(t)
	store := newPairTestStore(t)
	stages, keys := stagePairTestInputs(t, store)
	barriers := 0
	_, err := store.commitPair(context.Background(), stages, keys, func(name string) error {
		barriers++
		probeMutationGuardBusy(t, store, true)
		if name == store.staging {
			assertPairStagesConsumed(t, store, stages)
		}
		return syncDirectory(name)
	})
	if err != nil || barriers != 3 {
		t.Fatalf("pair barriers=%d error=%v", barriers, err)
	}
	if err := store.WithReclamationGuard(context.Background(), func() error { return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestReclamationGuardEffectCanReadAndDelete(t *testing.T) {
	requireMutationGuard(t)
	store := newPairTestStore(t)
	stage := stageBytes(t, store, []byte("guarded physical deletion"))
	key := "reclaim/object"
	if _, err := store.Commit(context.Background(), stage, key); err != nil {
		t.Fatal(err)
	}
	if err := store.WithReclamationGuard(context.Background(), func() error {
		if _, err := store.Stat(context.Background(), key); err != nil {
			return err
		}
		result, err := store.Open(context.Background(), key, 0, -1)
		if err != nil {
			return err
		}
		if err := result.Reader.Close(); err != nil {
			return err
		}
		if err := store.Delete(context.Background(), key); err != nil {
			return err
		}
		probeMutationGuardBusy(t, store, false)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Stat(context.Background(), key); !errors.Is(err, ErrObjectNotFound) {
		t.Fatal("guarded deletion did not remove object")
	}
}

func TestReclamationGuardFixedFileAndReservedNamespace(t *testing.T) {
	requireMutationGuard(t)
	store := newPairTestStore(t)
	name := filepath.Join(store.root, mutationGuardName)
	marker := []byte("stable inode contents")
	if err := os.WriteFile(name, marker, 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := store.WithReclamationGuard(context.Background(), func() error { return nil }); err != nil {
			t.Fatal(err)
		}
		stage := stageBytes(t, store, []byte("repeated bytes"))
		if _, err := store.Commit(context.Background(), stage, "stable/object"); err != nil {
			t.Fatal(err)
		}
	}
	after, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	actual, err := os.ReadFile(name)
	if err != nil || string(actual) != string(marker) || !os.SameFile(before, after) {
		t.Fatal("guard was replaced or truncated")
	}
	if err := filepath.WalkDir(store.root, func(name string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.Contains(entry.Name(), "lock") && name != filepath.Join(store.root, mutationGuardName) {
			t.Fatalf("unexpected additional lock file: %s", entry.Name())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{mutationGuardName, mutationGuardName + "/child"} {
		if err := validateObjectKey(key); err == nil {
			t.Fatal("guard namespace accepted")
		}
		if err := store.Delete(context.Background(), key); err == nil {
			t.Fatal("Delete accepted guard namespace")
		}
		if _, err := store.Stat(context.Background(), key); err == nil {
			t.Fatal("Stat accepted guard namespace")
		}
		if _, err := store.Open(context.Background(), key, 0, -1); err == nil {
			t.Fatal("Open accepted guard namespace")
		}
		stage := stageBytes(t, store, []byte("reserved key"))
		if _, err := store.Commit(context.Background(), stage, key); err == nil {
			t.Fatal("Commit accepted guard namespace")
		}
	}
	if err := validateObjectKey("ordinary/" + mutationGuardName); err != nil {
		t.Fatal("deeper ordinary basename rejected")
	}
}

func TestReclamationGuardRefusalsDoNotWrite(t *testing.T) {
	store := newPairTestStore(t)
	readOnly, err := NewReadOnlyLocalStore(store.backendKey, store.root)
	if err != nil {
		t.Fatal(err)
	}
	called := false
	if err := readOnly.WithReclamationGuard(context.Background(), func() error { called = true; return nil }); !errors.Is(err, ErrReadOnlyStore) {
		t.Fatal(err)
	}
	if called {
		t.Fatal("read-only callback ran")
	}
	if err := store.WithReclamationGuard(context.Background(), nil); err == nil {
		t.Fatal("nil callback accepted")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := store.WithReclamationGuard(ctx, func() error { called = true; return nil }); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if called {
		t.Fatal("cancelled callback ran")
	}
	if _, err := os.Lstat(filepath.Join(store.root, mutationGuardName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refusal created lock: %v", err)
	}
	if !mutationGuardSupported {
		if err := store.WithReclamationGuard(context.Background(), func() error { called = true; return nil }); !errors.Is(err, ErrReclamationUnsupported) {
			t.Fatal(err)
		}
		stage := stageBytes(t, store, []byte("unsupported platforms retain commits"))
		if _, err := store.Commit(context.Background(), stage, "unsupported/object"); err != nil {
			t.Fatal(err)
		}
	}
}

// The process protocol makes every wait finite and driven by explicit state:
// BLOCKED is emitted only after a real Commit/CommitPair timed out unchanged.
type mutationGuardChild struct {
	cmd    *exec.Cmd
	input  io.WriteCloser
	lines  chan string
	waited bool
}

func startMutationGuardChild(t *testing.T, store *LocalStore, mode string) *mutationGuardChild {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMutationGuardProcessHelper$")
	cmd.Env = append(os.Environ(), "CARLINA_GUARD_HELPER="+mode, "CARLINA_GUARD_ROOT="+store.root, "CARLINA_GUARD_BACKEND="+store.backendKey)
	input, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	child := &mutationGuardChild{cmd: cmd, input: input, lines: make(chan string, 8)}
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	go func() {
		defer close(child.lines)
		scanner := bufio.NewScanner(output)
		for scanner.Scan() {
			child.lines <- scanner.Text()
		}
	}()
	t.Cleanup(func() {
		_ = input.Close()
		if !child.waited {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
		cancel()
	})
	return child
}

func (child *mutationGuardChild) expect(t *testing.T, want string) {
	t.Helper()
	select {
	case got, ok := <-child.lines:
		if !ok || got != want {
			t.Fatalf("helper status=%q want=%q", got, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("helper protocol timed out")
	}
}
func (child *mutationGuardChild) send(t *testing.T, message string) {
	t.Helper()
	if _, err := fmt.Fprintln(child.input, message); err != nil {
		t.Fatal(err)
	}
}
func (child *mutationGuardChild) wait(t *testing.T) {
	t.Helper()
	err := child.cmd.Wait()
	child.waited = true
	if err != nil {
		t.Fatal(err)
	}
}

func TestMutationGuardProcessHelper(t *testing.T) {
	mode := os.Getenv("CARLINA_GUARD_HELPER")
	if mode == "" {
		return
	}
	store, err := NewLocalStore(os.Getenv("CARLINA_GUARD_BACKEND"), os.Getenv("CARLINA_GUARD_ROOT"))
	if err != nil {
		t.Fatal(err)
	}
	input := bufio.NewReader(os.Stdin)
	wait := func() {
		if _, err := input.ReadString('\n'); err != nil {
			t.Fatal(err)
		}
	}
	if mode == "shared" || mode == "exclusive" {
		release, err := store.acquireMutationGuard(context.Background(), mode == "exclusive")
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		fmt.Fprintln(os.Stdout, "HELD")
		wait()
		return
	}
	stages, _ := stagePairTestInputs(t, store)
	keys := [2]string{"guard-test/one", "guard-test/two"}
	commit := func(ctx context.Context) error {
		if mode == "pair" {
			_, err := store.CommitPair(ctx, stages, keys)
			return err
		}
		_, err := store.Commit(ctx, stages[0], keys[0])
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	err = commit(ctx)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("held guard did not cancel commit: %v", err)
	}
	for _, stage := range stages {
		name, err := store.stagePath(stage)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(name); err != nil {
			t.Fatal("waiting commit consumed stage")
		}
	}
	fmt.Fprintln(os.Stdout, "BLOCKED")
	wait()
	if err := commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(os.Stdout, "COMMITTED")
}
