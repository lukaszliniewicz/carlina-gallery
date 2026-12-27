//go:build !linux

package setupcheck

import (
	"context"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

func TestInitialHostInspectorFailsClosedOffLinux(t *testing.T) {
	status := NewInitialHostInspector().InspectInitialHost(context.Background(), initialHostOtherDocument(t))
	if status != InitialHostPreflightUnsupported {
		t.Fatalf("non-Linux initial host status = %q, want unsupported", status)
	}
}

func initialHostOtherDocument(t *testing.T) setup.InstallationDocument {
	t.Helper()
	input, _ := supportedInput(t)
	return input.Installation
}
