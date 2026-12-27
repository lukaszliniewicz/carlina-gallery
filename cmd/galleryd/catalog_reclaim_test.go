package main

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"
)

func TestCatalogReclaimRejectsInvalidConfirmationBeforeEnvironment(t *testing.T) {
	t.Setenv("CARLINA_DATABASE_URL", "")
	directory := t.TempDir() + "/must-not-be-created"
	t.Setenv("CARLINA_DERIVATIVE_DIRECTORY", directory)
	for _, args := range [][]string{
		{},
		{"--library-key", "photos", "--limit", "0"},
		{"--library-key", "photos", "--limit", "51"},
		{"--library-key", "photos", "--confirm", "private-marker/never-echo"},
		{"--library-key", "photos", "--timeout", "0"},
		{"--library-key", "photos", "--timeout", "16m"},
		{"--library-key", "photos", "private-marker/never-echo"},
	} {
		var stdout, stderr bytes.Buffer
		err := runCatalogReclaimDerivatives(args, &stdout, &stderr)
		if err == nil {
			t.Fatal("invalid maintenance request accepted")
		}
		combined := err.Error() + stdout.String() + stderr.String()
		if strings.Contains(combined, "private-marker") || strings.Contains(combined, "database") || strings.Contains(combined, "configured derivative store") {
			t.Fatalf("invalid maintenance request reached environment or echoed input: %s", combined)
		}
		if _, err := os.Lstat(directory); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("invalid maintenance request touched the configured store")
		}
	}
}
