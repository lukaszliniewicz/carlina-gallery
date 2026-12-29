package importsettings

import (
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/computer"
)

func TestLimits(t *testing.T) {
	if err := Default().Validate(); err != nil {
		t.Fatalf("Validate() of the defaults = %v", err)
	}
	const mib, tib = int64(1 << 20), int64(1 << 40)
	for name, test := range map[string]struct {
		file, space int64
		minutes     int
		valid       bool
	}{
		"smallest":                     {mib, mib, 1, true},
		"largest":                      {tib, tib, 7 * 24 * 60, true},
		"file too small":               {mib - 1, mib, 15, false},
		"file too large":               {tib + 1, tib + 1, 15, false},
		"space smaller than one file":  {2 * mib, 2*mib - 1, 15, false},
		"space too large":              {mib, tib + 1, 15, false},
		"no time between scans":        {mib, mib, 0, false},
		"more than a week to the next": {mib, mib, 7*24*60 + 1, false},
	} {
		limits := Limits{LargestFileBytes: test.file, TemporarySpaceBytes: test.space, RescanMinutes: test.minutes, Pace: PaceBackground}
		if err := limits.Validate(); (err == nil) != test.valid {
			t.Errorf("%s: Validate() = %v, want valid=%t", name, err, test.valid)
		}
	}
}

func TestPaceIsOneOfTwo(t *testing.T) {
	for pace, valid := range map[Pace]bool{PaceFull: true, PaceBackground: true, "": false, "slow": false} {
		limits := Default()
		limits.Pace = pace
		if err := limits.Validate(); (err == nil) != valid {
			t.Errorf("Validate() with the pace %q = %v, want valid=%t", pace, err, valid)
		}
	}
}

func TestAtOnceSuitsTheComputer(t *testing.T) {
	const gibibyte = 1 << 30
	for _, test := range []struct {
		processors       int
		memory           int64
		full, background int
	}{
		{6, 12 * gibibyte, 6, 1},
		{16, 64 * gibibyte, 16, 4},
		{16, 4 * gibibyte, 4, 4}, // The memory is for four.
		{4, 2 * gibibyte, 2, 1},
		{2, gibibyte / 2, 2, 1},
		{1, 8 * gibibyte, 1, 1},
		{8, 0, 2, 2}, // Nobody knows the memory.
	} {
		here := computer.Computer{Processors: test.processors, MemoryBytes: test.memory}
		if full, background := PaceFull.AtOnce(here), PaceBackground.AtOnce(here); full != test.full || background != test.background {
			t.Errorf("%d processors and %d bytes: %d and %d at a time, want %d and %d",
				test.processors, test.memory, full, background, test.full, test.background)
		}
	}
}

func TestMemoryIsHalfOfTheComputer(t *testing.T) {
	const gibibyte = 1 << 30
	for total, want := range map[int64]Memory{
		12 * gibibyte: {Shared: 4.5 * gibibyte, Waited: 1.5 * gibibyte},
		4 * gibibyte:  {Shared: 1.5 * gibibyte, Waited: gibibyte / 2},
		// A small one still has a place for a usual photo that somebody waits for.
		gibibyte: {Shared: gibibyte - usualPhotoBytes, Waited: usualPhotoBytes},
		0:        {Shared: gibibyte - usualPhotoBytes, Waited: usualPhotoBytes},
	} {
		if memory := MemoryOn(computer.Computer{MemoryBytes: total}); memory != want {
			t.Errorf("of %d bytes: %+v, want %+v", total, memory, want)
		}
	}
}

func TestTheModelForSearchLeavesProcessorsToOthers(t *testing.T) {
	t.Parallel()
	for processors, want := range map[int]int{0: 1, 1: 1, 2: 1, 4: 2, 8: 4, 32: 4} {
		here := computer.Computer{Processors: processors}
		if full, background := PaceFull.ModelThreads(here), PaceBackground.ModelThreads(here); full != want || background != 1 {
			t.Errorf("%d processors: %d threads, want %d, and %d in the background", processors, full, want, background)
		}
	}
}
