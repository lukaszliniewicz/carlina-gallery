// Package buildinfo describes the running Carlina Gallery binary.
package buildinfo

import (
	"regexp"
	"runtime/debug"
	"strings"
)

const ServiceName = "carlina-gallery"

var fullRevisionPattern = regexp.MustCompile(`^[0-9a-f]{40}(?:[0-9a-f]{24})?$`)

// SourceState describes whether the source used for the running binary has a
// trustworthy immutable revision. It is intentionally independent from the
// human-facing version and build timestamp.
type SourceState string

const (
	SourceStateUnknown  SourceState = "unknown"
	SourceStateClean    SourceState = "clean"
	SourceStateModified SourceState = "modified"
)

// SourceProvenance is the safe build provenance needed by code whose behavior
// is bound to an exact implementation, such as provider adapter validation.
// Revision is present only when it is a complete Git object identifier.
type SourceProvenance struct {
	Revision string      `json:"revision,omitempty"`
	State    SourceState `json:"state"`
}

// Trusted reports whether provenance identifies a clean, immutable source
// revision. Unknown and modified source must never authorize adapter work.
func (provenance SourceProvenance) Trusted() bool {
	return provenance.State == SourceStateClean && fullRevisionPattern.MatchString(provenance.Revision)
}

// readBuildInfo is a narrow test seam around Go's build settings. Production
// code always uses runtime/debug.ReadBuildInfo.
var readBuildInfo = debug.ReadBuildInfo

// Info is injected at build time for releases and uses explicit development
// values for local builds.
type Info struct {
	Name      string `json:"name"`
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	BuildTime string `json:"build_time"`

	provenance SourceProvenance
}

// New normalizes build metadata so API responses never contain empty values.
func New(version, commit, buildTime string) Info {
	if version == "" {
		version = "dev"
	}
	if commit == "" {
		commit = "none"
	}
	if buildTime == "" {
		buildTime = "unknown"
	}

	return Info{
		Name:      ServiceName,
		Version:   version,
		Commit:    commit,
		BuildTime: buildTime,
		provenance: SourceProvenance{
			State: SourceStateUnknown,
		},
	}
}

// Current combines link-time metadata with Go's VCS build settings. A normal
// `go run` or `go build` has no link-time commit, but Go still records
// vcs.revision and vcs.modified when it can establish them. Packaged builds
// may provide a complete commit plus explicit dirty state through ldflags.
// Any disagreement or incomplete evidence is represented as untrusted rather
// than guessed.
func Current(version, commit, buildTime, sourceModified string) Info {
	info := New(version, commit, buildTime)
	build, buildOK := readBuildInfo()
	info.provenance = deriveSourceProvenance(info.Commit, sourceModified, build, buildOK)
	return info
}

// NewWithProvenance constructs an Info value with explicit provenance for
// tests and embedding-independent tooling. Normal executable construction
// should use Current so direct Go builds can recover VCS metadata.
func NewWithProvenance(version, commit, buildTime, revision string, state SourceState) Info {
	info := New(version, commit, buildTime)
	info.provenance = normalizeProvenance(revision, state)
	return info
}

// SourceProvenance returns a value copy of the running binary's safe source
// identity. It intentionally contains no host path, build command, or time.
func (info Info) SourceProvenance() SourceProvenance {
	return info.provenance
}

func deriveSourceProvenance(explicitRevision, explicitModified string, build *debug.BuildInfo, buildOK bool) SourceProvenance {
	explicit := sourceEvidence{revision: normalizeRevision(explicitRevision), state: parseSourceState(explicitModified)}
	vcs := sourceEvidence{state: SourceStateUnknown}
	if buildOK && build != nil {
		vcs = buildInfoEvidence(build.Settings)
	}
	if explicit.state == SourceStateModified || vcs.state == SourceStateModified {
		return SourceProvenance{Revision: chooseMatchingRevision(explicit.revision, vcs.revision), State: SourceStateModified}
	}
	if explicit.revision != "" && vcs.revision != "" && explicit.revision != vcs.revision {
		return SourceProvenance{State: SourceStateUnknown}
	}
	if explicit.state == SourceStateClean && explicit.revision != "" {
		return SourceProvenance{Revision: explicit.revision, State: SourceStateClean}
	}
	if vcs.state == SourceStateClean && vcs.revision != "" {
		return SourceProvenance{Revision: vcs.revision, State: SourceStateClean}
	}
	return SourceProvenance{State: SourceStateUnknown}
}

type sourceEvidence struct {
	revision string
	state    SourceState
}

func buildInfoEvidence(settings []debug.BuildSetting) sourceEvidence {
	var revision, modified string
	for _, setting := range settings {
		switch setting.Key {
		case "vcs.revision":
			revision = setting.Value
		case "vcs.modified":
			modified = setting.Value
		}
	}
	return sourceEvidence{revision: normalizeRevision(revision), state: parseSourceState(modified)}
}

func normalizeProvenance(revision string, state SourceState) SourceProvenance {
	revision = normalizeRevision(revision)
	if state != SourceStateClean && state != SourceStateModified {
		return SourceProvenance{State: SourceStateUnknown}
	}
	if state == SourceStateClean && revision == "" {
		return SourceProvenance{State: SourceStateUnknown}
	}
	return SourceProvenance{Revision: revision, State: state}
}

func normalizeRevision(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if !fullRevisionPattern.MatchString(value) {
		return ""
	}
	return value
}

func parseSourceState(value string) SourceState {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "false", "clean":
		return SourceStateClean
	case "true", "modified", "dirty":
		return SourceStateModified
	default:
		return SourceStateUnknown
	}
}

func chooseMatchingRevision(first, second string) string {
	if first != "" && (second == "" || first == second) {
		return first
	}
	if second != "" && first == "" {
		return second
	}
	return ""
}
