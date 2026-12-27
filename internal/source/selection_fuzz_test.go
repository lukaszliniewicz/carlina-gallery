package source

import "testing"

func FuzzNormalizeSelectionPath(f *testing.F) {
	for _, seed := range []string{"/", "/Photos/Carliná", "/Photos/Carlin\u0301", "/Photos/", "//Photos", "/../Photos", "/a\\b"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, value string) {
		canonical, err := NormalizeSelectionPath(value)
		if err != nil {
			return
		}
		second, err := NormalizeSelectionPath(canonical)
		if err != nil || second != canonical {
			t.Fatalf("normalization was not idempotent: %q -> %q -> %q, %v", value, canonical, second, err)
		}
		if len(canonical) > maximumSelectionPathBytes || canonical[0] != '/' {
			t.Fatalf("normalization produced invalid canonical path %q", canonical)
		}
	})
}

func FuzzCompileSelection(f *testing.F) {
	for _, seed := range []struct {
		matcher string
		pattern string
	}{
		{matcher: "exact", pattern: "/Photos/Carliná"},
		{matcher: "prefix", pattern: "/Photos"},
		{matcher: "glob", pattern: "/Photos/**/cover?.jpg"},
		{matcher: "regex", pattern: `/Photos/.*`},
		{matcher: "regex", pattern: "("},
	} {
		f.Add(seed.matcher, seed.pattern)
	}
	f.Fuzz(func(t *testing.T, matcher, pattern string) {
		compiled, err := CompileSelection(SelectionDefinition{
			Name: "fuzz", DefaultAction: SelectionInclude, CaseMode: SelectionCaseFolded,
			Rules: []SelectionRule{{Action: SelectionExclude, Matcher: SelectionMatcher(matcher), Pattern: pattern}},
		})
		if err != nil {
			return
		}
		if compiled.Digest() == "" || len(compiled.CanonicalJSON()) == 0 {
			t.Fatal("compiled selection lost canonical semantics")
		}
		_, _ = compiled.Decide("/Photos/fuzz.jpg")
	})
}
