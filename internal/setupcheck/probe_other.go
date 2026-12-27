//go:build !linux

package setupcheck

import (
	"context"
	"errors"
	"runtime"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

// NewLinuxProbe exists on non-Linux builds solely so the package remains
// compilable. Its observations intentionally make the supported profile fail.
func NewLinuxProbe() Probe { return unsupportedProbe{} }

type unsupportedProbe struct{}

func (unsupportedProbe) Host() (HostObservation, error) {
	return HostObservation{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, Platform: PlatformUnknown}, nil
}
func (unsupportedProbe) ServiceAccount(string) (AccountObservation, error) {
	return AccountObservation{}, errors.New("unsupported host")
}
func (unsupportedProbe) Path(string) (PathObservation, error) {
	return PathObservation{}, errors.New("unsupported host")
}
func (unsupportedProbe) ReleaseLink(string) (ReleaseLinkObservation, error) {
	return ReleaseLinkObservation{}, errors.New("unsupported host")
}
func (unsupportedProbe) ReleaseTree(context.Context, string, []byte, []byte, setup.ReleaseManifest) (TreeObservation, error) {
	return TreeObservation{}, errors.New("unsupported host")
}
