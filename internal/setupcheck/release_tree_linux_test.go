//go:build linux

package setupcheck

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

func TestVerifyReleaseTreeExactPayload(t *testing.T) {
	root, manifest, encoded, signature, _ := releaseTreeFixture(t)
	if !verifyTestReleaseTree(root, encoded, signature, manifest, nil) {
		t.Fatal("verifyReleaseTree() = false, want exact tree pass")
	}
	t.Run("symlink", func(t *testing.T) {
		root, manifest, encoded, signature, payloadPath := releaseTreeFixture(t)
		if err := os.Remove(payloadPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/tmp/elsewhere", payloadPath); err != nil {
			t.Fatal(err)
		}
		if verifyTestReleaseTree(root, encoded, signature, manifest, nil) {
			t.Fatal("symlink payload passed")
		}
	})
	t.Run("special", func(t *testing.T) {
		root, manifest, encoded, signature, _ := releaseTreeFixture(t)
		if err := unix.Mkfifo(filepath.Join(root, "fifo"), 0o600); err != nil {
			t.Fatal(err)
		}
		if verifyTestReleaseTree(root, encoded, signature, manifest, nil) {
			t.Fatal("special file passed")
		}
	})
	t.Run("extra", func(t *testing.T) {
		root, manifest, encoded, signature, _ := releaseTreeFixture(t)
		if err := os.WriteFile(filepath.Join(root, "unexpected"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if verifyTestReleaseTree(root, encoded, signature, manifest, nil) {
			t.Fatal("extra payload passed")
		}
	})
	t.Run("empty extra directory", func(t *testing.T) {
		root, manifest, encoded, signature, _ := releaseTreeFixture(t)
		if err := os.Mkdir(filepath.Join(root, "unexpected-directory"), 0o755); err != nil {
			t.Fatal(err)
		}
		if verifyTestReleaseTree(root, encoded, signature, manifest, nil) {
			t.Fatal("empty extra directory passed")
		}
	})
	t.Run("missing", func(t *testing.T) {
		root, manifest, encoded, signature, payloadPath := releaseTreeFixture(t)
		if err := os.Remove(payloadPath); err != nil {
			t.Fatal(err)
		}
		if verifyTestReleaseTree(root, encoded, signature, manifest, nil) {
			t.Fatal("missing payload passed")
		}
	})
	t.Run("hash", func(t *testing.T) {
		root, manifest, encoded, signature, payloadPath := releaseTreeFixture(t)
		if err := os.WriteFile(payloadPath, []byte("changed release bytes\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if verifyTestReleaseTree(root, encoded, signature, manifest, nil) {
			t.Fatal("hash change passed")
		}
	})
	t.Run("mode", func(t *testing.T) {
		root, manifest, encoded, signature, payloadPath := releaseTreeFixture(t)
		if err := os.Chmod(payloadPath, 0o644); err != nil {
			t.Fatal(err)
		}
		if verifyTestReleaseTree(root, encoded, signature, manifest, nil) {
			t.Fatal("mode change passed")
		}
	})
	t.Run("mutation during read", func(t *testing.T) {
		root, manifest, encoded, signature, payloadPath := releaseTreeFixture(t)
		if verifyTestReleaseTree(root, encoded, signature, manifest, func(string) {
			_ = os.WriteFile(payloadPath, []byte("changed release bytes\n"), 0o755)
		}) {
			t.Fatal("mutation during read passed")
		}
	})
	t.Run("entry added during walk", func(t *testing.T) {
		root, manifest, encoded, signature, _ := releaseTreeFixture(t)
		if verifyTestReleaseTree(root, encoded, signature, manifest, func(string) {
			if err := os.WriteFile(filepath.Join(root, "late-entry"), []byte("late"), 0o644); err != nil {
				t.Fatal(err)
			}
		}) {
			t.Fatal("entry added during walk passed")
		}
	})
	t.Run("entry added to visited directory", func(t *testing.T) {
		root, manifest, encoded, signature, _ := releaseTreeFixture(t)
		visited, added := false, false
		valid := verifyTestReleaseTree(root, encoded, signature, manifest, func(relative string) {
			if relative == "scripts/libraw-capabilities.cpp" {
				visited = true
			}
			if relative != "web/index.html" {
				return
			}
			if !visited {
				t.Fatal("scripts directory was not visited before web payload")
			}
			if err := os.WriteFile(filepath.Join(root, "scripts", "late-entry"), []byte("late"), 0o644); err != nil {
				t.Fatal(err)
			}
			added = true
		})
		if !added {
			t.Fatal("visited-directory addition was not exercised")
		}
		if valid {
			t.Fatal("entry added to visited directory passed")
		}
	})
	t.Run("visited payload replaced with symlink", func(t *testing.T) {
		root, manifest, encoded, signature, _ := releaseTreeFixture(t)
		visited, replaced := false, false
		valid := verifyTestReleaseTree(root, encoded, signature, manifest, func(relative string) {
			if relative == "scripts/carlina-vips" {
				visited = true
			}
			if relative != "web/index.html" {
				return
			}
			if !visited {
				t.Fatal("scripts payload was not visited before web payload")
			}
			payload := filepath.Join(root, "scripts", "carlina-vips")
			if err := os.Remove(payload); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("build-media-stack.sh", payload); err != nil {
				t.Fatal(err)
			}
			replaced = true
		})
		if !replaced {
			t.Fatal("visited-payload replacement was not exercised")
		}
		if valid {
			t.Fatal("visited payload replaced with symlink passed")
		}
	})
	t.Run("sidecar bytes changed after initial read", func(t *testing.T) {
		root, manifest, encoded, signature, _ := releaseTreeFixture(t)
		changed := false
		valid := verifyTestReleaseTree(root, encoded, signature, manifest, func(relative string) {
			if relative != "web/index.html" {
				return
			}
			altered := bytes.Clone(signature)
			altered[0] ^= 1
			if err := os.WriteFile(filepath.Join(root, setup.ReleaseManifestSignatureFilename), altered, 0o644); err != nil {
				t.Fatal(err)
			}
			changed = true
		})
		if !changed {
			t.Fatal("late sidecar mutation was not exercised")
		}
		if valid {
			t.Fatal("changed sidecar bytes passed")
		}
	})
	t.Run("root directory mode", func(t *testing.T) {
		root, manifest, encoded, signature, _ := releaseTreeFixture(t)
		if err := os.Chmod(root, 0o700); err != nil {
			t.Fatal(err)
		}
		if verifyTestReleaseTree(root, encoded, signature, manifest, nil) {
			t.Fatal("wrong release root mode passed")
		}
	})
	t.Run("nested directory mode", func(t *testing.T) {
		root, manifest, encoded, signature, _ := releaseTreeFixture(t)
		if err := os.Chmod(filepath.Join(root, "web"), 0o700); err != nil {
			t.Fatal(err)
		}
		if verifyTestReleaseTree(root, encoded, signature, manifest, nil) {
			t.Fatal("wrong nested directory mode passed")
		}
	})
	t.Run("wrong payload owner", func(t *testing.T) {
		root, manifest, encoded, signature, payloadPath := releaseTreeFixture(t)
		if os.Geteuid() == 0 {
			if err := os.Chown(payloadPath, 1, 1); err != nil {
				t.Fatal(err)
			}
			if verifyTestReleaseTree(root, encoded, signature, manifest, nil) {
				t.Fatal("wrong payload owner passed")
			}
			return
		}
		if matchesReleaseOwner(treeFileIdentity{uid: os.Geteuid() + 1, gid: os.Getegid()}, os.Geteuid(), os.Getegid()) {
			t.Fatal("synthetic wrong payload owner matched")
		}
	})
	t.Run("wrong sidecar owner", func(t *testing.T) {
		root, manifest, encoded, signature, _ := releaseTreeFixture(t)
		sidecar := filepath.Join(root, setup.ReleaseManifestFilename)
		if os.Geteuid() == 0 {
			if err := os.Chown(sidecar, 1, 1); err != nil {
				t.Fatal(err)
			}
			if verifyTestReleaseTree(root, encoded, signature, manifest, nil) {
				t.Fatal("wrong sidecar owner passed")
			}
			return
		}
		if matchesReleaseOwner(treeFileIdentity{uid: os.Geteuid(), gid: os.Getegid() + 1}, os.Geteuid(), os.Getegid()) {
			t.Fatal("synthetic wrong sidecar owner matched")
		}
	})
}

func TestVerifyReleaseTreeContextStopsAtReadBoundary(t *testing.T) {
	root, manifest, encoded, signature, _ := releaseTreeFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	if verifyReleaseTreeForOwnerWithAncestorSafetyContext(ctx, root, encoded, signature, manifest, os.Geteuid(), os.Getegid(), func(string) {
		cancel()
	}, false) {
		t.Fatal("cancelled release-tree verification passed")
	}
}

func TestVerifyReleaseTreeProductionRequiresRootOwnershipAndSafeAncestors(t *testing.T) {
	root, manifest, encoded, signature, _ := releaseTreeFixture(t)
	valid := verifyReleaseTree(root, encoded, signature, manifest)
	if valid {
		t.Fatal("temporary production fixture with unsafe ancestors passed")
	}
	if !verifyTestReleaseTree(root, encoded, signature, manifest, nil) {
		t.Fatal("private test seam did not preserve unprivileged payload verification")
	}
	if verifyReleaseTreeForOwnerWithAncestorSafety(root, encoded, signature, manifest, os.Geteuid(), os.Getegid(), nil, true) {
		t.Fatal("ancestor-enforcing test seam accepted an unsafe temporary parent")
	}
}

func TestVerifyReleaseTreeRejectsMountBoundaryWhenPermitted(t *testing.T) {
	root, manifest, encoded, signature, _ := releaseTreeFixture(t)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "web")
	if err := unix.Mount(outside, target, "", unix.MS_BIND, ""); err != nil {
		if err == unix.EPERM || err == unix.EACCES {
			t.Skip("bind mounts require unavailable privilege")
		}
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unix.Unmount(target, 0); err != nil {
			t.Errorf("Unmount() error = %v", err)
		}
	})
	if verifyTestReleaseTree(root, encoded, signature, manifest, nil) {
		t.Fatal("bind-mounted payload passed")
	}
}

func releaseTreeFixture(t *testing.T) (string, setup.ReleaseManifest, []byte, []byte, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "release")
	files := []struct {
		path string
		mode os.FileMode
		data []byte
	}{
		{"galleryd", 0o755, []byte("gallery release payload\n")},
		{"scripts/build-media-stack.sh", 0o755, []byte("#!/bin/bash\nexit 0\n")},
		{"scripts/carlina-vips", 0o755, []byte("#!/bin/bash\nexit 0\n")},
		{"scripts/carlina-vipsheader", 0o755, []byte("#!/bin/bash\nexit 0\n")},
		{"scripts/libraw-capabilities.cpp", 0o644, []byte("int main() { return 0; }\n")},
		{"web/index.html", 0o644, []byte("<!doctype html>\n")},
	}
	entries := make([]setup.ReleaseFileEntry, 0, len(files))
	for _, file := range files {
		path := filepath.Join(root, filepath.FromSlash(file.path))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, file.data, file.mode); err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(file.data)
		entries = append(entries, setup.ReleaseFileEntry{Path: file.path, Mode: uint32(file.mode), Length: int64(len(file.data)), SHA256: fmtHex(digest[:])})
	}
	payloadPath := filepath.Join(root, "galleryd")
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(payloadPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "web"), 0o755); err != nil {
		t.Fatal(err)
	}
	manifest, err := setup.SealReleaseManifest(setup.ReleaseManifest{
		Version: setup.ReleaseManifestVersion, KeyID: "release-test", Revision: string(bytes.Repeat([]byte("a"), 40)), SchemaMin: 1, SchemaMax: 1, MediaStackIdentity: "libvips-test",
		RuntimeContract: setup.ReleaseRuntimeContractV5,
		Files:           entries,
	})
	if err != nil {
		t.Fatalf("SealReleaseManifest() error = %v", err)
	}
	encoded, err := setup.MarshalReleaseManifest(manifest)
	if err != nil {
		t.Fatalf("MarshalReleaseManifest() error = %v", err)
	}
	privateKey := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{5}, ed25519.SeedSize))
	signature := ed25519.Sign(privateKey, encoded)
	if err := os.WriteFile(filepath.Join(root, setup.ReleaseManifestFilename), encoded, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, setup.ReleaseManifestSignatureFilename), signature, 0o644); err != nil {
		t.Fatal(err)
	}
	return root, manifest, encoded, signature, payloadPath
}

func verifyTestReleaseTree(root string, manifestBytes, signature []byte, manifest setup.ReleaseManifest, beforeRead func(string)) bool {
	return verifyReleaseTreeForOwner(root, manifestBytes, signature, manifest, os.Geteuid(), os.Getegid(), beforeRead)
}
