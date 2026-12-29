// Package buildinfo describes the running Carlina Gallery binary.
package buildinfo

const ServiceName = "carlina-gallery"

// Info is injected at build time.
type Info struct {
	Version   string
	Commit    string
	BuildTime string
}

// New puts words in place of what a local build does not say.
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
	return Info{Version: version, Commit: commit, BuildTime: buildTime}
}
