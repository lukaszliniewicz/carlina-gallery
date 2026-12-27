//go:build linux

package storage

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestReclamationGuardAcquisitionPreservesCorrectInodeCTime(t *testing.T) {
	store := newPairTestStore(t)
	name := filepath.Join(store.root, mutationGuardName)
	if err := os.WriteFile(name, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var before unix.Stat_t
	if err := unix.Stat(name, &before); err != nil {
		t.Fatal(err)
	}
	if before.Mode&0o7777 != 0o600 {
		t.Fatalf("fixture guard permissions are not already correct: %#o", before.Mode)
	}
	for range 3 {
		if err := store.WithReclamationGuard(context.Background(), func() error { return nil }); err != nil {
			t.Fatal(err)
		}
		stage := stageBytes(t, store, []byte("ctime single commit"))
		if _, err := store.Commit(context.Background(), stage, "ctime/single"); err != nil {
			t.Fatal(err)
		}
		stages, keys := stagePairTestInputs(t, store)
		if _, err := store.CommitPair(context.Background(), stages, keys); err != nil {
			t.Fatal(err)
		}
	}
	var after unix.Stat_t
	if err := unix.Stat(name, &after); err != nil {
		t.Fatal(err)
	}
	if before.Dev != after.Dev || before.Ino != after.Ino || before.Ctim != after.Ctim {
		t.Fatalf("guard acquisition changed already-correct inode or ctime: before=(%d,%d,%v) after=(%d,%d,%v)",
			before.Dev, before.Ino, before.Ctim, after.Dev, after.Ino, after.Ctim)
	}
}

func TestReclamationGuardCancelledWaitDoesNotLeak(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMutationGuardLinuxLeakHelper$")
	cmd.Env = append(os.Environ(), "CARLINA_GUARD_LEAK_HELPER=1")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("isolated descriptor/goroutine check: %v\n%s", err, output)
	}
}

func TestMutationGuardLinuxLeakHelper(t *testing.T) {
	if os.Getenv("CARLINA_GUARD_LEAK_HELPER") != "1" {
		return
	}
	store := newPairTestStore(t)
	stage := stageBytes(t, store, []byte("cancelled waiter must retain this stage"))
	stages, keys := stagePairTestInputs(t, store)
	countFDs := func() int {
		entries, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Fatal(err)
		}
		return len(entries)
	}
	if err := store.WithReclamationGuard(context.Background(), func() error {
		// Warm the runtime's timer/netpoll state before measuring descriptors.
		ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
		_, err := store.acquireMutationGuard(ctx, false)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		beforeFDs, beforeGoroutines := countFDs(), runtime.NumGoroutine()
		for i := range 60 {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Millisecond)
			var err error
			switch i % 3 {
			case 0:
				err = store.WithReclamationGuard(ctx, func() error { t.Error("waiting callback executed"); return nil })
			case 1:
				_, err = store.Commit(ctx, stage, "cancelled/single")
			case 2:
				_, err = store.CommitPair(ctx, stages, keys)
			}
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("waiting operation did not cancel: %v", err)
			}
		}
		if got := countFDs(); got != beforeFDs {
			t.Fatalf("waiting leaked descriptors: before=%d after=%d", beforeFDs, got)
		}
		// A context deadline callback can still be finishing on one runtime goroutine.
		if got := runtime.NumGoroutine(); got > beforeGoroutines+1 {
			t.Fatalf("waiting leaked goroutines: before=%d after=%d", beforeGoroutines, got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Stat(context.Background(), "cancelled/single"); !errors.Is(err, ErrObjectNotFound) {
		t.Fatal("cancelled commit published bytes")
	}
	for _, key := range keys {
		if _, err := store.Stat(context.Background(), key); !errors.Is(err, ErrObjectNotFound) {
			t.Fatal("cancelled pair published bytes")
		}
	}
	for _, stage := range append(stages[:], stage) {
		name, err := store.stagePath(stage)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(name); err != nil {
			t.Fatal("cancelled commit consumed staged bytes")
		}
	}
}
