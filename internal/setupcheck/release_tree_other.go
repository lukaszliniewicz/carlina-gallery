//go:build !linux

package setupcheck

import (
	"context"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

func verifyReleaseTree(string, []byte, []byte, setup.ReleaseManifest) bool { return false }
func verifyReleaseTreeContext(context.Context, string, []byte, []byte, setup.ReleaseManifest) bool {
	return false
}
