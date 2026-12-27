package media

import (
	"fmt"
	"math"
)

const (
	deepZoomMemoryBaseBytes int64 = 512 << 20
	deepZoomMemoryCapBytes  int64 = 2 << 30
)

// EstimateDeepZoomMemory returns the bounded admission weight for one
// corrected, display-oriented source. The estimate includes fixed native
// process/cache overhead and eight bytes per source pixel, capped at 2 GiB of
// pixel working memory. It is an admission weight, not a promise that native
// allocations can never exceed it; the service cgroup remains the final bound.
func EstimateDeepZoomMemory(width, height int) (int64, error) {
	if width < 1 || height < 1 {
		return 0, fmt.Errorf("source dimensions must be positive")
	}
	if int64(width) > math.MaxInt64/int64(height) {
		return 0, fmt.Errorf("source pixel count overflows")
	}
	pixels := int64(width) * int64(height)
	if pixels > math.MaxInt64/8 {
		return 0, fmt.Errorf("source memory estimate overflows")
	}
	decodeBytes := pixels * 8
	if decodeBytes > deepZoomMemoryCapBytes {
		decodeBytes = deepZoomMemoryCapBytes
	}
	if decodeBytes > math.MaxInt64-deepZoomMemoryBaseBytes {
		return 0, fmt.Errorf("source memory estimate overflows")
	}
	return deepZoomMemoryBaseBytes + decodeBytes, nil
}
