//go:build !linux

package releasepack

import "context"

func createBuildWorkspace() (string, func(), error) {
	return "", func() {}, ErrUnsupported
}

func snapshotHead(context.Context, CommandRunner, toolchain, string, string, string) (string, error) {
	return "", ErrUnsupported
}
