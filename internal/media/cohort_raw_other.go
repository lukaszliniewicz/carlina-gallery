//go:build !unix

package media

import (
	"fmt"
	"os"
)

func openProtectedCohortRaw(string) (*os.File, error) {
	return nil, fmt.Errorf("protected external RAW qualification is unsupported on this platform")
}
