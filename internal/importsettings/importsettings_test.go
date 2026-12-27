package importsettings

import "testing"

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
		limits := Limits{LargestFileBytes: test.file, TemporarySpaceBytes: test.space, RescanMinutes: test.minutes}
		if err := limits.Validate(); (err == nil) != test.valid {
			t.Errorf("%s: Validate() = %v, want valid=%t", name, err, test.valid)
		}
	}
}
