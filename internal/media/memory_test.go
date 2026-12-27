package media

import (
	"math"
	"strconv"
	"testing"
)

func TestEstimateDerivativeDecodeMemoryIsBounded(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		width       int
		height      int
		want        int64
		wantFailure bool
	}{
		{name: "ordinary", width: 6000, height: 4000, want: (512 << 20) + 6000*4000*8},
		{name: "pixel cap", width: 65_535, height: 65_535, want: (512 << 20) + (2 << 30)},
		{name: "zero", width: 0, height: 1, wantFailure: true},
		{name: "negative", width: 1, height: -1, wantFailure: true},
	}
	if strconv.IntSize == 64 {
		tests = append(tests, struct {
			name        string
			width       int
			height      int
			want        int64
			wantFailure bool
		}{name: "overflow", width: math.MaxInt, height: 2, wantFailure: true})
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := EstimateDerivativeDecodeMemory(test.width, test.height)
			if test.wantFailure {
				if err == nil {
					t.Fatalf("EstimateDerivativeDecodeMemory() = %d, nil", got)
				}
				return
			}
			if err != nil || got != test.want {
				t.Fatalf("EstimateDerivativeDecodeMemory() = %d, %v; want %d, nil", got, err, test.want)
			}
		})
	}
}
