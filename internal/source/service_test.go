package source

import (
	"errors"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

func TestNormalizeByteRange(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		value   string
		size    int64
		want    string
		wantErr bool
	}{
		{name: "absent", size: 10},
		{name: "one byte", value: "bytes=0-0", size: 10, want: "bytes=0-0"},
		{name: "open end", value: "bytes=4-", size: 10, want: "bytes=4-9"},
		{name: "clamped end", value: "bytes=4-99", size: 10, want: "bytes=4-9"},
		{name: "suffix", value: "bytes=-3", size: 10, want: "bytes=7-9"},
		{name: "oversized suffix", value: "bytes=-99", size: 10, want: "bytes=0-9"},
		{name: "multiple", value: "bytes=0-1,4-5", size: 10, wantErr: true},
		{name: "past end", value: "bytes=10-", size: 10, wantErr: true},
		{name: "backwards", value: "bytes=5-4", size: 10, wantErr: true},
		{name: "zero suffix", value: "bytes=-0", size: 10, wantErr: true},
		{name: "wrong unit", value: "items=0-1", size: 10, wantErr: true},
		{name: "signed start", value: "bytes=+1-2", size: 10, wantErr: true},
		{name: "signed end", value: "bytes=1-+2", size: 10, wantErr: true},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got, err := normalizeByteRange(test.value, test.size)
			if test.wantErr {
				var rangeErr RangeError
				if !errors.Is(err, ErrInvalidRange) || !errors.As(err, &rangeErr) || rangeErr.Size != test.size {
					t.Fatalf("normalizeByteRange() error = %v", err)
				}
				return
			}
			if err != nil || got != test.want {
				t.Fatalf("normalizeByteRange() = %q, %v; want %q", got, err, test.want)
			}
		})
	}
}

func TestLocalRangeBounds(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		value     string
		wantStart int64
		wantEnd   int64
		wantErr   bool
	}{
		{value: "bytes=0-0", wantStart: 0, wantEnd: 0},
		{value: "bytes=7-9", wantStart: 7, wantEnd: 9},
		{value: "bytes=-3", wantErr: true},
		{value: "bytes=9-7", wantErr: true},
		{value: "not-a-range", wantErr: true},
	} {
		start, end, err := localRangeBounds(test.value)
		if test.wantErr {
			if err == nil {
				t.Errorf("localRangeBounds(%q) error = nil", test.value)
			}
			continue
		}
		if err != nil || start != test.wantStart || end != test.wantEnd {
			t.Errorf("localRangeBounds(%q) = %d, %d, %v; want %d, %d", test.value, start, end, err, test.wantStart, test.wantEnd)
		}
	}
}

func TestCoordinatorAllowsManagementOnlyRuntimeWithoutProviders(t *testing.T) {
	t.Parallel()
	coordinator, err := NewCoordinatorWithOptions(&Repository{}, nil, nil, CoordinatorOptions{})
	if err != nil {
		t.Fatalf("NewCoordinatorWithOptions(management only) = %v", err)
	}
	if coordinator == nil || coordinator.localRoots != nil || coordinator.credentials != nil || coordinator.nextcloud != nil {
		t.Fatalf("management-only coordinator = %+v", coordinator)
	}
	if _, err := coordinator.CreateGrant(t.Context(), identity.Session{}, CreateGrantInput{}, "request"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("CreateGrant without DAV provider = %v, want ErrNotFound", err)
	}
}

func TestCoordinatorConfiguresBoundedLocalOriginalSpooling(t *testing.T) {
	t.Parallel()
	coordinator, err := NewCoordinatorWithOptions(&Repository{}, nil, nil, CoordinatorOptions{
		OriginalMaxBytes: 64, OriginalTimeout: 30 * time.Second,
		LocalOriginalSpoolConcurrency: 3, LocalOriginalSpoolBytes: 96,
	})
	if err != nil {
		t.Fatal(err)
	}
	if coordinator.localOriginalSpools == nil || coordinator.localOriginalSpools.maximum != 3 ||
		coordinator.localOriginalSpools.bytes != 96 || coordinator.originalTimeout != 30*time.Second {
		t.Fatalf("local spool configuration = %+v timeout=%s", coordinator.localOriginalSpools, coordinator.originalTimeout)
	}
	if _, err := NewCoordinatorWithOptions(&Repository{}, nil, nil, CoordinatorOptions{
		OriginalMaxBytes: 64, OriginalTimeout: 30 * time.Second, LocalOriginalSpoolBytes: -1,
	}); err == nil {
		t.Fatal("negative local spool byte cap error = nil")
	}
}

func TestMaterializableMediaTypeRequiresCanonicalSupportedValue(t *testing.T) {
	t.Parallel()

	for _, mediaType := range []string{"image/jpeg", "image/tiff", "image/x-carlina-nef", "image/x-carlina-cr3"} {
		if !materializableMediaType(mediaType) {
			t.Errorf("materializableMediaType(%q) = false", mediaType)
		}
	}
	for _, mediaType := range []string{"image/x-nikon-nef", "image/x-dcraw", "image/svg+xml", "image/unknown"} {
		if materializableMediaType(mediaType) {
			t.Errorf("materializableMediaType(%q) = true", mediaType)
		}
	}
}
