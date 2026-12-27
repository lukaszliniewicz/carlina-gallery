package capturedate

import (
	"strings"
	"testing"
	"time"
)

func TestFilenameV1ConservativeCandidates(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		filename  string
		want      time.Time
		precision Precision
		ok        bool
	}{
		{name: "compact day", filename: "IMG_20240229.jpg", want: time.Date(2024, 2, 29, 0, 0, 0, 0, time.UTC), precision: PrecisionDay, ok: true},
		{name: "separated day", filename: "scan-2024-02-29.tiff", want: time.Date(2024, 2, 29, 0, 0, 0, 0, time.UTC), precision: PrecisionDay, ok: true},
		{name: "compact second", filename: "IMG_20240229T235959.nef", want: time.Date(2024, 2, 29, 23, 59, 59, 0, time.UTC), precision: PrecisionSecond, ok: true},
		{name: "compact underscore second", filename: "IMG_20240229_235959.nef", want: time.Date(2024, 2, 29, 23, 59, 59, 0, time.UTC), precision: PrecisionSecond, ok: true},
		{name: "separated second", filename: "scan 2024-02-29 23.59.59.tiff", want: time.Date(2024, 2, 29, 23, 59, 59, 0, time.UTC), precision: PrecisionSecond, ok: true},
		{name: "unicode delimiter", filename: "scan•2024-02-29_23-59-59•.png", want: time.Date(2024, 2, 29, 23, 59, 59, 0, time.UTC), precision: PrecisionSecond, ok: true},
		{name: "same repeated candidate", filename: "20240229-copy-2024-02-29.jpg", want: time.Date(2024, 2, 29, 0, 0, 0, 0, time.UTC), precision: PrecisionDay, ok: true},
		{name: "basename only", filename: "/source/2024-02-29/photo.jpg", ok: false},
		{name: "extension ignored", filename: "photo.jpg.2024-02-29", ok: false},
		{name: "IMAG sequence is not a date", filename: "IMAG0160.jpg", ok: false},
		{name: "ASCII word boundary", filename: "photo20240229.jpg", ok: false},
		{name: "Unicode word boundary", filename: "é20240229.jpg", ok: false},
		{name: "invalid leap day", filename: "IMG_20230229.jpg", ok: false},
		{name: "invalid day", filename: "IMG_20240132.jpg", ok: false},
		{name: "invalid full time", filename: "IMG_2024-01-01 24-00-00.jpg", ok: false},
		{name: "invalid full does not degrade", filename: "IMG_2024-01-01 24-00-00.jpg", ok: false},
		{name: "outside plausible year", filename: "IMG_18991231.jpg", ok: false},
		{name: "distinct candidates", filename: "20240101-and-20240102.jpg", ok: false},
		{name: "day and second are distinct", filename: "2024-01-01_20240102T030405.jpg", ok: false},
		{name: "control", filename: "IMG_20240101\x00.jpg", ok: false},
		{name: "bounded length", filename: strings.Repeat("x", maximumFilenameBytes) + "_20240101.jpg", ok: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got := FilenameV1(test.filename)
			if !test.ok {
				if got != nil {
					t.Fatalf("FilenameV1() = %+v, want nil", got)
				}
				return
			}
			if got == nil || got.Precision != test.precision || !got.CapturedLocal.Equal(test.want) {
				t.Fatalf("FilenameV1() = %+v, want local=%s precision=%q", got, test.want, test.precision)
			}
		})
	}
}

func TestFilenameV1DoesNotExposeRawSourceText(t *testing.T) {
	t.Parallel()

	candidate := FilenameV1("private-folder/holiday_2024-02-29.jpg")
	if candidate == nil || candidate.CapturedLocal.Year() != 2024 || candidate.Precision != PrecisionDay {
		t.Fatalf("FilenameV1() = %+v", candidate)
	}
}
