//go:build !linux

package cpuinstall

import (
	"context"
	"testing"
)

func TestUnavailablePlatform(t *testing.T) {
	if _, e := Install(context.Background()); e != ErrUnavailable {
		t.Fatal(e)
	}
	if e := Verify(context.Background()); e != ErrUnavailable {
		t.Fatal(e)
	}
	if e := VerifyRemoved(context.Background()); e != ErrUnavailable {
		t.Fatal(e)
	}
	if e := Remove(context.Background()); e != ErrUnavailable {
		t.Fatal(e)
	}
}
