//go:build integration && linux

package cpuinstall

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// These explicitly selected, parent-controlled native tests are skipped
// without both environment variables. The parent selects the fresh-install
// test first, then the removal test only after stopping model/browser work:
//
// CARLINA_CPU_TEST_ROOT: an absolute scratch root with protected root-owned
// ancestors, disjoint from Root. Fresh installation requires it to be absent;
// removal requires an existing matching complete payload. Both retain ownership
// metadata, and fresh installation retains its payload for parent inspection.
//
// CARLINA_CPU_TEST_ARTIFACTS: a directory containing the exact 45 manifest
// filenames (flat layout) prepared from already verified public cache files.
// Files are opened without following links and are rehashed during publication.
// No production environment variable can select this loader or scratch root.
func managedCPUIntegrationInputs(t *testing.T) (installer, string) {
	t.Helper()
	root, cache := os.Getenv("CARLINA_CPU_TEST_ROOT"), os.Getenv("CARLINA_CPU_TEST_ARTIFACTS")
	if root == "" && cache == "" {
		t.Skip("explicit managed CPU integration inputs absent")
	}
	if root == "" || cache == "" || os.Geteuid() != 0 {
		t.Fatal("managed CPU integration requires both paths and root")
	}
	if !filepath.IsAbs(root) || filepath.Clean(root) != root || root == "/" || root == Root || strings.HasPrefix(root, Root+"/") || strings.HasPrefix(Root, root+"/") {
		t.Fatal("unsafe integration scratch root")
	}
	if !filepath.IsAbs(cache) || filepath.Clean(cache) != cache {
		t.Fatal("invalid local artifact directory")
	}
	// Production host, profile and privilege checks still apply. Only the two
	// explicitly private test inputs below differ from the production installer.
	i, e := production()
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(i.client.CloseIdleConnections)
	i.root = root
	i.open = func(create bool) (*tree, error) { return openTree(root, 0, create) }
	return i, cache
}

func TestManagedCPUFreshLocalArtifacts(t *testing.T) {
	i, cache := managedCPUIntegrationInputs(t)
	if _, e := os.Lstat(i.root); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("integration requires fresh scratch root")
	}
	cacheFD, e := unix.Open(cache, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if e != nil {
		t.Fatal("local artifact directory unavailable")
	}
	defer unix.Close(cacheFD)
	copied := 0
	i.artifactSource = func(ctx context.Context, a artifact, w io.Writer) error {
		fd, e := unix.Openat(cacheFD, a.Filename, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
		if e != nil {
			return ErrDownload
		}
		file := os.NewFile(uintptr(fd), "cached-artifact")
		defer file.Close()
		info, e := file.Stat()
		if e != nil || !info.Mode().IsRegular() || info.Size() != a.Bytes {
			return ErrDownload
		}
		n, e := io.Copy(w, io.LimitReader(contextReader{ctx, file}, a.Bytes+1))
		if e != nil || n != a.Bytes {
			return ErrDownload
		}
		copied++
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	first, e := i.install(ctx)
	if e != nil {
		t.Fatal(e)
	}
	if first.Status != "installed" || copied != 45 {
		t.Fatal("fresh installation did not consume exact profile")
	}
	if e = i.verify(ctx); e != nil {
		t.Fatal(e)
	}
	second, e := i.install(ctx)
	if e != nil {
		t.Fatal(e)
	}
	if second.Status != "unchanged" || copied != 45 {
		t.Fatal("rerun copied artifacts or changed payload")
	}
	t.Log("managed CPU scratch installation verified and retained for parent inspection")
}

// TestManagedCPURemoveLocalArtifacts must be selected only after the parent has
// stopped users of this exact scratch payload. It never reinstalls artifacts.
func TestManagedCPURemoveLocalArtifacts(t *testing.T) {
	i, _ := managedCPUIntegrationInputs(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	// This requires a matching complete payload; an empty foreign directory is
	// rejected before any removal. No cache loader is enabled in this test.
	if e := i.verify(ctx); e != nil {
		t.Fatal(e)
	}
	if e := i.remove(ctx); e != nil {
		t.Fatal(e)
	}
	if e := i.verifyRemoved(ctx); e != nil {
		t.Fatal(e)
	}
	if e := i.remove(ctx); e != nil {
		t.Fatal(e)
	}
	if e := i.verifyRemoved(ctx); e != nil {
		t.Fatal(e)
	}
	t.Log("managed CPU scratch payload removed; protected root and ownership receipt retained")
}
