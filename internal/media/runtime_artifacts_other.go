//go:build !linux || !amd64

package media

import (
	"context"
	"os"
)

func runtimeArtifactDigest(context.Context, RuntimeArtifactOptions) (string, error) {
	return "", errRuntimeArtifacts
}

func openRuntimeArtifactFile(string) (*os.File, error) {
	return nil, errRuntimeArtifacts
}
