//go:build linux

package capturetime

import (
	"os"
	"path/filepath"
	"testing"
)

func TestProductionResolverAcceptsZone1970CommentColumn(t *testing.T) {
	root := t.TempDir()
	utc, err := os.ReadFile(filepath.Join(systemZoneinfoRoot, "UTC"))
	if err != nil {
		t.Skipf("UTC TZif fixture unavailable: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "tzdata.zi"), []byte("# version 2026a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "Asia"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "UTC"), utc, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "Asia", "Dubai"), utc, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "zone1970.tab"), []byte("AE\t+2518+05518\tAsia/Dubai\tGulf Standard Time\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	resolver, err := newProductionResolver(root)
	if err != nil {
		t.Fatalf("newProductionResolver(comment column) error = %v", err)
	}
	if zone, err := resolver.CanonicalZone("Asia/Dubai"); err != nil || zone != "Asia/Dubai" {
		t.Fatalf("CanonicalZone(Asia/Dubai) = %q, %v", zone, err)
	}
}

func TestNewProductionResolverStartsFromSystemAuthority(t *testing.T) {
	resolver, err := NewProductionResolver()
	if err != nil {
		t.Fatalf("NewProductionResolver() error = %v", err)
	}
	if resolver.TZDataVersion() == "" {
		t.Fatal("NewProductionResolver() returned an empty tzdata version")
	}
}
