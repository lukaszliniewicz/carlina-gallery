//go:build linux

package upload

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestSpoolRejectsFIFO(t *testing.T) {
	spool := newTestSpool(t)
	token := newTestSpoolToken(t)
	path := filepath.Join(spool.root, token)
	if err := unix.Mkfifo(path, spoolFileMode); err != nil {
		t.Fatal(err)
	}
	object := SpoolObject{Token: token, Bytes: 1, SHA256: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"}
	if _, err := spool.Open(context.Background(), object); !errors.Is(err, ErrSpoolUnavailable) {
		t.Fatalf("Open(FIFO) error = %v, want ErrSpoolUnavailable", err)
	}
	if err := spool.Remove(context.Background(), token); !errors.Is(err, ErrSpoolUnavailable) {
		t.Fatalf("Remove(FIFO) error = %v, want ErrSpoolUnavailable", err)
	}
}
