package catalog

import (
	"errors"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

func TestNormalizeByteRange(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		requested      ByteRange
		total          int64
		offset, length int64
	}{
		{name: "full", requested: ByteRange{}, total: 100, offset: 0, length: -1},
		{name: "open ended", requested: ByteRange{Present: true, Start: 20, End: -1}, total: 100, offset: 20, length: 80},
		{name: "bounded", requested: ByteRange{Present: true, Start: 20, End: 39}, total: 100, offset: 20, length: 20},
		{name: "clamped end", requested: ByteRange{Present: true, Start: 90, End: 200}, total: 100, offset: 90, length: 10},
		{name: "suffix", requested: ByteRange{Present: true, Start: 15, Suffix: true}, total: 100, offset: 85, length: 15},
		{name: "large suffix", requested: ByteRange{Present: true, Start: 150, Suffix: true}, total: 100, offset: 0, length: 100},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			offset, length, err := normalizeByteRange(test.requested, test.total)
			if err != nil || offset != test.offset || length != test.length {
				t.Fatalf("normalizeByteRange() = %d,%d,%v, want %d,%d", offset, length, err, test.offset, test.length)
			}
		})
	}
	for _, invalid := range []ByteRange{
		{Present: true, Start: 100, End: -1},
		{Present: true, Start: 20, End: 10},
		{Present: true, Start: 0, Suffix: true},
	} {
		if _, _, err := normalizeByteRange(invalid, 100); !errors.Is(err, storage.ErrRangeNotSatisfiable) {
			t.Errorf("normalizeByteRange(%+v) error = %v", invalid, err)
		}
	}
}

func TestNormalizeRequestedFormats(t *testing.T) {
	t.Parallel()

	formats, err := normalizeRequestedFormats([]string{" JXL ", "avif", "jxl"})
	if err != nil || len(formats) != 2 || formats[0] != "avif" || formats[1] != "jxl" {
		t.Fatalf("normalizeRequestedFormats() = %v, %v", formats, err)
	}
	if _, err := normalizeRequestedFormats([]string{"jxl;Q=100"}); !errors.Is(err, ErrUnsupportedDerivativeVariant) {
		t.Fatalf("normalizeRequestedFormats(invalid) error = %v", err)
	}
}
