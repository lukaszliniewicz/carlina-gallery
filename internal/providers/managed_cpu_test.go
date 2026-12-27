package providers

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestManagedCPUBearerRequiresPrivateRegularFile(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "token")
	secret := bytes.Repeat([]byte("synthetic-only-token-"), 4)
	if err := os.WriteFile(path, secret, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadManagedCPUBearerFile(path)
	if err != nil || !bytes.Equal(got, secret) {
		t.Fatal("private managed token did not load")
	}
	clear(got)
	for _, mode := range []os.FileMode{0o640, 0o660, 0o644, 0o700} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadManagedCPUBearerFile(path); err == nil {
			t.Fatal("unsafe managed token permissions accepted")
		}
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadManagedCPUBearerFile(link); err == nil || strings.Contains(err.Error(), root) {
		t.Fatal("managed token symlink was accepted or exposed its path")
	}
}
