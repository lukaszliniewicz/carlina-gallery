package media

import (
	"context"
	"errors"
)

// RuntimeArtifactOptions selects the sealed native commands and output profile.
type RuntimeArtifactOptions struct {
	VIPSCommand               string
	VIPSHeaderCommand         string
	LibRawCapabilitiesCommand string
	ICCProfile                string
}

var errRuntimeArtifacts = errors.New("native runtime artifacts unavailable")

// RuntimeArtifactDigest captures the bytes and resolution of the native runtime.
// Refusals deliberately do not expose paths, loader output, or partial proofs.
func RuntimeArtifactDigest(ctx context.Context, opts RuntimeArtifactOptions) (string, error) {
	if ctx == nil {
		return "", errRuntimeArtifacts
	}
	digest, err := runtimeArtifactDigest(ctx, opts)
	if err != nil {
		return "", errRuntimeArtifacts
	}
	return digest, nil
}

func nativeRuntimeEnvironment() []string {
	return []string{"LC_ALL=C", "LANG=C", "PATH=/usr/bin:/bin"}
}
