//go:build !linux

package releasepack

import (
	"context"
	"io"
)

// Run has no weaker process-control fallback outside Linux. BuildPackage
// returns ErrUnsupported before this boundary is reached.
func (ExecRunner) Run(context.Context, Command) ([]byte, error) {
	return nil, ErrUnsupported
}

func (ExecRunner) RunStream(context.Context, Command, func(io.Reader) error) error {
	return ErrUnsupported
}
