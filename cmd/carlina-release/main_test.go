package main

import (
	"bytes"
	"errors"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/releasepack"
)

func TestRunRequiresExplicitAbsoluteSensitivePaths(t *testing.T) {
	t.Parallel()
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	err := run([]string{"package", "--version", "v1.2.3", "--schema-min", "16", "--schema-max", "16", "--key-id", "release-test", "--key-file", "relative.key", "--output", "/tmp/bundle"}, &stdout, &stderr)
	if !errors.Is(err, releasepack.ErrInvalidInput) {
		t.Fatalf("run() error = %v", err)
	}
	if stdout.Len() != 0 {
		t.Fatalf("run() wrote output on invalid input: %q", stdout.String())
	}
}
