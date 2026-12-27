//go:build !linux

package main

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupcheck"
)

func TestUnsupportedSetupCredentialAuthorityProbeFailsClosed(t *testing.T) {
	if got := newSetupCredentialAuthorityProbeRunner().probe(context.Background(), setup.InstallationDocument{}); got != setupcheck.StatusBlocked {
		t.Fatalf("unsupported runner status = %s", got)
	}
	if err := runSetupCredentialAuthorityProbe(nil, &bytes.Buffer{}, &bytes.Buffer{}); !errors.Is(err, errSetupCredentialAuthorityProbeUnavailable) {
		t.Fatalf("unsupported probe error = %v", err)
	}
}
