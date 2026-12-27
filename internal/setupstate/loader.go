package setupstate

import "github.com/lukaszliniewicz/carlina-gallery/internal/setupcheck"

// LoadCode is the closed, non-sensitive outcome of loading installed setup
// authority. It deliberately says which authority stage was unavailable, not
// which path, syscall, or document bytes caused it.
type LoadCode string

const (
	LoadInstallationUnavailable    LoadCode = "installation_unavailable"
	LoadReleaseStateUnavailable    LoadCode = "release_state_unavailable"
	LoadLocalRootsUnavailable      LoadCode = "local_roots_unavailable"
	LoadReleaseEnvelopeUnavailable LoadCode = "release_envelope_unavailable"
	LoadReady                      LoadCode = "ready"
)

// Result contains the greatest sealed setupcheck input that could be loaded.
// Input may therefore be partial when Code is not LoadReady. There is no
// error field: callers receive neither filesystem paths nor syscall details.
// ReleaseSignature is retained only because setupcheck.Input requires the
// fixed-length detached signature to verify the selected envelope.
type Result struct {
	Input setupcheck.Input
	Code  LoadCode
}

// Ready reports whether Input contains every authority document and the exact
// release envelope required by setupcheck.
func (result Result) Ready() bool { return result.Code == LoadReady }

// LoadInstalled loads only the installed authority at
// /etc/carlina-gallery/setup.json. Production callers cannot supply an
// alternate path.
func LoadInstalled(target setupcheck.ReleaseTarget) Result { return loadInstalled(target) }
