//go:build linux || darwin || dragonfly || freebsd || netbsd || openbsd

package storage

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestReclamationGuardRejectsSpecialAndSymlinkPaths(t *testing.T) {
	for _, kind := range []string{"symlink", "directory", "fifo"} {
		t.Run(kind, func(t *testing.T) {
			store := newPairTestStore(t)
			name := filepath.Join(store.root, mutationGuardName)
			target := filepath.Join(t.TempDir(), "outside")
			if err := os.WriteFile(target, []byte("untouched"), 0o640); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "symlink":
				if err := os.Symlink(target, name); err != nil {
					t.Fatal(err)
				}
			case "directory":
				if err := os.Mkdir(name, 0o700); err != nil {
					t.Fatal(err)
				}
			case "fifo":
				if err := unix.Mkfifo(name, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			called := false
			if err := store.WithReclamationGuard(context.Background(), func() error { called = true; return nil }); err == nil {
				t.Fatal("unsafe guard path accepted")
			}
			if called {
				t.Fatal("unsafe guard ran effect")
			}
			stage := stageBytes(t, store, []byte("no guard bypass"))
			if _, err := store.Commit(context.Background(), stage, "unsafe/single"); err == nil {
				t.Fatal("Commit bypassed unsafe guard")
			}
			stages, keys := stagePairTestInputs(t, store)
			if _, err := store.CommitPair(context.Background(), stages, keys); err == nil {
				t.Fatal("CommitPair bypassed unsafe guard")
			}
			if data, err := os.ReadFile(target); err != nil || string(data) != "untouched" {
				t.Fatal("guard followed or changed symlink target")
			}
			if info, err := os.Stat(target); err != nil || info.Mode().Perm() != 0o640 {
				t.Fatal("guard changed symlink target permissions")
			}
		})
	}
}

func TestReclamationGuardPrivateMode(t *testing.T) {
	store := newPairTestStore(t)
	name := filepath.Join(store.root, mutationGuardName)
	if err := os.WriteFile(name, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := store.WithReclamationGuard(context.Background(), func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(name)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("guard permissions: %v %v", info, err)
	}
}
