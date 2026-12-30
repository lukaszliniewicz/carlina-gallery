package source

import (
	"errors"
	"strings"
	"sync"
	"testing"
)

func TestNormalizeSelectionPath(t *testing.T) {
	t.Parallel()
	decomposed := "/Photos/Carlina\u0301"
	for _, test := range []struct {
		name  string
		input string
		want  string
	}{
		{name: "root", input: "/", want: "/"},
		{name: "single trailing slash", input: "/Photos/", want: "/Photos"},
		{name: "an accent stays as it is written", input: decomposed, want: decomposed},
		{name: "odd characters", input: "/Photos\\Albums/a\tb", want: "/Photos\\Albums/a\tb"},
		{name: "meaningful whitespace is preserved", input: "/ Photos/Album ", want: "/ Photos/Album "},
		{name: "asterisk is a valid literal path character", input: "/Photos/*", want: "/Photos/*"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := NormalizeSelectionPath(test.input)
			if err != nil || got != test.want {
				t.Fatalf("NormalizeSelectionPath(%q) = %q, %v; want %q, nil", test.input, got, err, test.want)
			}
		})
	}
	for _, input := range []string{
		"", "Photos", "//", "//Photos", "/Photos//Albums", "/Photos//", "/Photos/.", "/Photos/..",
		"/Photos/\x00", string([]byte{'/', 0xff}),
		"/" + strings.Repeat("a", maximumSelectionPathBytes),
	} {
		if _, err := NormalizeSelectionPath(input); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("NormalizeSelectionPath(%q) error = %v, want ErrInvalidInput", input, err)
		}
	}
}

func TestRootRelativeSelectionPath(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name     string
		root     string
		absolute string
		want     string
		valid    bool
	}{
		{name: "configured root", root: "/Photos", absolute: "/Photos", want: "/", valid: true},
		{name: "direct child", root: "/Photos", absolute: "/Photos/cover.jpg", want: "/cover.jpg", valid: true},
		{name: "nested descendant", root: "/Photos", absolute: "/Photos/2026/cover.jpg", want: "/2026/cover.jpg", valid: true},
		{name: "DAV root", root: "/", absolute: "/Photos/cover.jpg", want: "/Photos/cover.jpg", valid: true},
		{name: "component boundary", root: "/Photos", absolute: "/Photos-old/cover.jpg"},
		{name: "outside root", root: "/Photos", absolute: "/Elsewhere/cover.jpg"},
		{name: "noncanonical root", root: "/Photos/", absolute: "/Photos/cover.jpg"},
		{name: "noncanonical absolute", root: "/Photos", absolute: "/Photos/cover.jpg/"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := RootRelativeSelectionPath(test.root, test.absolute)
			if test.valid {
				if err != nil || got != test.want {
					t.Fatalf("RootRelativeSelectionPath(%q, %q) = %q, %v; want %q, nil",
						test.root, test.absolute, got, err, test.want)
				}
				return
			}
			if !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("RootRelativeSelectionPath(%q, %q) error = %v, want ErrInvalidInput", test.root, test.absolute, err)
			}
		})
	}
}

func TestSelectionMatchersAndPrecedence(t *testing.T) {
	t.Parallel()
	compiled := mustCompileSelection(t, SelectionDefinition{
		Name: "matcher test", DefaultAction: SelectionInclude, CaseMode: SelectionCaseSensitive,
		Rules: []SelectionRule{
			{Action: SelectionExclude, Matcher: SelectionMatchExact, Pattern: "/private"},
			{Action: SelectionExclude, Matcher: SelectionMatchPrefix, Pattern: "/family"},
			{Action: SelectionExclude, Matcher: SelectionMatchGlob, Pattern: "/albums/*/cover?.jpg"},
			{Action: SelectionExclude, Matcher: SelectionMatchGlob, Pattern: "/archive/**"},
			{Action: SelectionExclude, Matcher: SelectionMatchRegex, Pattern: `/regex/[0-9]+\.jpg`},
			{Action: SelectionInclude, Matcher: SelectionMatchExact, Pattern: "/family/keep.jpg"},
			{Action: SelectionExclude, Matcher: SelectionMatchRegex, Pattern: `/diary|/diary/.*|/scan\.(tif|tiff)`},
		},
	})
	for _, test := range []struct {
		path        string
		included    bool
		winningRule *int
	}{
		{path: "/ordinary.jpg", included: true},
		{path: "/private", included: false, winningRule: pointer(0)},
		{path: "/private/nested.jpg", included: true},
		{path: "/family", included: false, winningRule: pointer(1)},
		{path: "/family-old/cover.jpg", included: true},
		{path: "/family/keep.jpg", included: true, winningRule: pointer(5)},
		{path: "/albums/2026/cover1.jpg", included: false, winningRule: pointer(2)},
		{path: "/albums/2026/nested/cover1.jpg", included: true},
		{path: "/albums/2026/cover12.jpg", included: true},
		{path: "/archive", included: false, winningRule: pointer(3)},
		{path: "/archive/2026/cover.jpg", included: false, winningRule: pointer(3)},
		{path: "/regex/123.jpg", included: false, winningRule: pointer(4)},
		{path: "/other/regex/123.jpg", included: true},
		{path: "/regex/123.jpg.bak", included: true},
		{path: "/diary/2026/page.jpg", included: false, winningRule: pointer(6)},
		{path: "/scan.tiff", included: false, winningRule: pointer(6)},
		{path: "/scan.tiffs", included: true},
		{path: "/old/diary", included: true},
	} {
		decision, err := compiled.Decide(test.path)
		if err != nil {
			t.Fatalf("Decide(%q) error = %v", test.path, err)
		}
		if decision.Path != test.path || decision.Included != test.included {
			t.Fatalf("Decide(%q) = %+v, want included=%t", test.path, decision, test.included)
		}
		if test.winningRule == nil {
			if decision.WinningRule != nil {
				t.Fatalf("Decide(%q) winning rule = %+v, want nil", test.path, decision.WinningRule)
			}
			continue
		}
		if decision.WinningRule == nil || decision.WinningRule.Ordinal != *test.winningRule {
			t.Fatalf("Decide(%q) winning rule = %+v, want ordinal %d", test.path, decision.WinningRule, *test.winningRule)
		}
	}

}

// The rules are about names as people read them.
func TestSelectionRulesApplyToOddNames(t *testing.T) {
	t.Parallel()
	for _, rule := range []SelectionRule{
		{Matcher: SelectionMatchPrefix, Pattern: "/Carlin\u00e1"},
		{Matcher: SelectionMatchGlob, Pattern: "/Carlin\u00e1/**"},
		{Matcher: SelectionMatchRegex, Pattern: "/Carlin\u00e1/.*"},
	} {
		rule.Action = SelectionExclude
		compiled := mustCompileSelection(t, SelectionDefinition{
			Name: "odd names", DefaultAction: SelectionInclude, CaseMode: SelectionCaseSensitive, Rules: []SelectionRule{rule},
		})
		const path = "/Carlina\u0301/new\nline \\.jpg"
		if decision, err := compiled.Decide(path); err != nil || decision.Included || decision.Path != path {
			t.Errorf("%s decides %+v, %v", rule.Matcher, decision, err)
		}
	}
}

func TestSelectionDefaultAndCaseModes(t *testing.T) {
	t.Parallel()
	defaultExclude := mustCompileSelection(t, SelectionDefinition{
		Name: "default exclude", DefaultAction: SelectionExclude, CaseMode: SelectionCaseSensitive,
	})
	decision, err := defaultExclude.Decide("/anything.jpg")
	if err != nil || decision.Included || decision.Action != SelectionExclude || decision.WinningRule != nil {
		t.Fatalf("default decision = %+v, %v", decision, err)
	}
	sensitive := mustCompileSelection(t, SelectionDefinition{
		Name: "case sensitive", DefaultAction: SelectionExclude, CaseMode: SelectionCaseSensitive,
		Rules: []SelectionRule{{Action: SelectionInclude, Matcher: SelectionMatchExact, Pattern: "/Photos/Á.jpg"}},
	})
	folded := mustCompileSelection(t, SelectionDefinition{
		Name: "case folded", DefaultAction: SelectionExclude, CaseMode: SelectionCaseFolded,
		Rules: []SelectionRule{{Action: SelectionInclude, Matcher: SelectionMatchExact, Pattern: "/Photos/Á.jpg"}},
	})
	for _, test := range []struct {
		name     string
		compiled *CompiledSelection
		included bool
	}{
		{name: "sensitive does not fold", compiled: sensitive, included: false},
		{name: "folded applies Unicode default case fold", compiled: folded, included: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			decision, err := test.compiled.Decide("/photos/á.jpg")
			if err != nil || decision.Included != test.included {
				t.Fatalf("Decide(case mode) = %+v, %v; want included %t", decision, err, test.included)
			}
		})
	}
	if got := folded.Definition().Rules[0].Pattern; got != "/photos/á.jpg" {
		t.Fatalf("folded canonical pattern = %q", got)
	}
	foldedRegex := mustCompileSelection(t, SelectionDefinition{
		Name: "case-folded regex", DefaultAction: SelectionExclude, CaseMode: SelectionCaseFolded,
		Rules: []SelectionRule{{Action: SelectionInclude, Matcher: SelectionMatchRegex, Pattern: `/photos/[a-z]+\.jpg`}},
	})
	decision, err = foldedRegex.Decide("/PHOTOS/UPPER.JPG")
	if err != nil || !decision.Included {
		t.Fatalf("folded regex decision = %+v, %v; want included", decision, err)
	}
	for _, pattern := range []string{`/Photos/literal`, `\P{L}+`} {
		_, err := CompileSelection(SelectionDefinition{
			Name: "unstable folded regex", DefaultAction: SelectionInclude, CaseMode: SelectionCaseFolded,
			Rules: []SelectionRule{{Action: SelectionExclude, Matcher: SelectionMatchRegex, Pattern: pattern}},
		})
		if !errors.Is(err, ErrInvalidInput) || !strings.Contains(err.Error(), "stable under Unicode case folding") {
			t.Fatalf("CompileSelection(folded regex %q) error = %v, want fold-stability error", pattern, err)
		}
	}
}

func TestSelectionDigestIsCanonicalAndSemantic(t *testing.T) {
	t.Parallel()
	defaultDefinition := SelectionDefinition{
		DefaultAction: SelectionInclude, CaseMode: SelectionCaseSensitive,
	}
	compiled := mustCompileSelection(t, defaultDefinition)
	if got, want := string(compiled.CanonicalJSON()), `{"case_mode":"sensitive","default_action":"include","rules":[]}`; got != want {
		t.Fatalf("CanonicalJSON() = %s, want %s", got, want)
	}
	if got, want := compiled.Digest(), "e546332b72dbb9c048b90c8b99e22f228607fab3f96ac288c6925b69a80387ff"; got != want {
		t.Fatalf("Digest() = %s, want %s", got, want)
	}
	withAnotherName := defaultDefinition
	withAnotherName.Name = "an unrelated display name"
	if got := mustCompileSelection(t, withAnotherName).Digest(); got != compiled.Digest() {
		t.Fatalf("display name changed semantic digest: %s != %s", got, compiled.Digest())
	}
	ordered := SelectionDefinition{
		Name: "ordered", DefaultAction: SelectionInclude, CaseMode: SelectionCaseSensitive,
		Rules: []SelectionRule{
			{Action: SelectionExclude, Matcher: SelectionMatchPrefix, Pattern: "/private"},
			{Action: SelectionInclude, Matcher: SelectionMatchExact, Pattern: "/private/keep.jpg"},
		},
	}
	first := mustCompileSelection(t, ordered)
	second := mustCompileSelection(t, ordered)
	if first.Digest() != second.Digest() || string(first.CanonicalJSON()) != string(second.CanonicalJSON()) {
		t.Fatalf("same semantics gave unstable digest/json: %s/%s", first.Digest(), second.Digest())
	}
	reordered := ordered
	reordered.Rules = []SelectionRule{ordered.Rules[1], ordered.Rules[0]}
	if got := mustCompileSelection(t, reordered).Digest(); got == first.Digest() {
		t.Fatal("rule order did not affect digest")
	}
	for _, different := range []SelectionDefinition{
		{Name: "different default", DefaultAction: SelectionExclude, CaseMode: SelectionCaseSensitive, Rules: ordered.Rules},
		{Name: "different case", DefaultAction: SelectionInclude, CaseMode: SelectionCaseFolded, Rules: ordered.Rules},
		{Name: "different pattern", DefaultAction: SelectionInclude, CaseMode: SelectionCaseSensitive,
			Rules: []SelectionRule{{Action: SelectionExclude, Matcher: SelectionMatchPrefix, Pattern: "/other"}}},
	} {
		if got := mustCompileSelection(t, different).Digest(); got == first.Digest() {
			t.Fatalf("semantic change did not affect digest: %+v", different)
		}
	}
}

func TestCompileSelectionRejectsInvalidDefinitions(t *testing.T) {
	t.Parallel()
	valid := SelectionDefinition{
		Name: "valid", DefaultAction: SelectionInclude, CaseMode: SelectionCaseSensitive,
		Rules: []SelectionRule{{Action: SelectionExclude, Matcher: SelectionMatchExact, Pattern: "/private"}},
	}
	tooMany := valid
	tooMany.Rules = make([]SelectionRule, maximumSelectionRules+1)
	for index := range tooMany.Rules {
		tooMany.Rules[index] = valid.Rules[0]
	}
	for _, test := range []struct {
		name       string
		definition SelectionDefinition
	}{
		{name: "invalid UTF-8 name", definition: SelectionDefinition{Name: string([]byte{0xff}), DefaultAction: SelectionInclude, CaseMode: SelectionCaseSensitive}},
		{name: "long name", definition: SelectionDefinition{Name: strings.Repeat("a", maximumSelectionName+1), DefaultAction: SelectionInclude, CaseMode: SelectionCaseSensitive}},
		{name: "too many rules", definition: tooMany},
		{name: "invalid action", definition: SelectionDefinition{Name: "bad action", DefaultAction: "drop", CaseMode: SelectionCaseSensitive}},
		{name: "invalid case mode", definition: SelectionDefinition{Name: "bad case", DefaultAction: SelectionInclude, CaseMode: "filesystem"}},
		{name: "invalid matcher", definition: SelectionDefinition{Name: "bad matcher", DefaultAction: SelectionInclude, CaseMode: SelectionCaseSensitive,
			Rules: []SelectionRule{{Action: SelectionInclude, Matcher: "substring", Pattern: "/x"}}}},
		{name: "long pattern", definition: SelectionDefinition{Name: "long pattern", DefaultAction: SelectionInclude, CaseMode: SelectionCaseSensitive,
			Rules: []SelectionRule{{Action: SelectionInclude, Matcher: SelectionMatchRegex, Pattern: strings.Repeat("a", maximumSelectionPattern+1)}}}},
		{name: "invalid regex", definition: SelectionDefinition{Name: "bad regex", DefaultAction: SelectionInclude, CaseMode: SelectionCaseSensitive,
			Rules: []SelectionRule{{Action: SelectionInclude, Matcher: SelectionMatchRegex, Pattern: "("}}}},
		{name: "regex NUL", definition: SelectionDefinition{Name: "regex NUL", DefaultAction: SelectionInclude, CaseMode: SelectionCaseSensitive,
			Rules: []SelectionRule{{Action: SelectionInclude, Matcher: SelectionMatchRegex, Pattern: "/x\x00"}}}},
		{name: "regex control", definition: SelectionDefinition{Name: "regex control", DefaultAction: SelectionInclude, CaseMode: SelectionCaseSensitive,
			Rules: []SelectionRule{{Action: SelectionInclude, Matcher: SelectionMatchRegex, Pattern: "/x\n"}}}},
		{name: "cross component glob embedded", definition: SelectionDefinition{Name: "bad glob", DefaultAction: SelectionInclude, CaseMode: SelectionCaseSensitive,
			Rules: []SelectionRule{{Action: SelectionInclude, Matcher: SelectionMatchGlob, Pattern: "/foo/**bar"}}}},
		{name: "glob not root relative", definition: SelectionDefinition{Name: "bad glob root", DefaultAction: SelectionInclude, CaseMode: SelectionCaseSensitive,
			Rules: []SelectionRule{{Action: SelectionInclude, Matcher: SelectionMatchGlob, Pattern: "foo/*"}}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := CompileSelection(test.definition); !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("CompileSelection(%+v) error = %v, want ErrInvalidInput", test.definition, err)
			}
		})
	}
}

func TestRulesTakeOddNames(t *testing.T) {
	t.Parallel()
	compiled := mustCompileSelection(t, SelectionDefinition{
		Name: "odd names", DefaultAction: SelectionInclude, CaseMode: SelectionCaseSensitive,
		Rules: []SelectionRule{
			{Action: SelectionExclude, Matcher: SelectionMatchPrefix, Pattern: "/with\ttab"},
			{Action: SelectionExclude, Matcher: SelectionMatchGlob, Pattern: "/two\nlines/*.jpg"},
		},
	})
	for path, included := range map[string]bool{"/with\ttab/a.jpg": false, "/two\nlines/a.jpg": false, "/two lines/a.jpg": true} {
		if decision, err := compiled.Decide(path); err != nil || decision.Included != included {
			t.Errorf("%q comes in: %t, %v", path, decision.Included, err)
		}
	}
	for _, matcher := range []SelectionMatcher{SelectionMatchPrefix, SelectionMatchExact, SelectionMatchGlob} {
		if _, err := CompileSelection(SelectionDefinition{Name: "NUL", DefaultAction: SelectionInclude, CaseMode: SelectionCaseSensitive,
			Rules: []SelectionRule{{Action: SelectionExclude, Matcher: matcher, Pattern: "/x\x00"}}}); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%s with NUL: %v", matcher, err)
		}
	}
}

func TestCompiledSelectionIsConcurrencySafe(t *testing.T) {
	compiled := mustCompileSelection(t, SelectionDefinition{
		Name: "concurrent", DefaultAction: SelectionExclude, CaseMode: SelectionCaseFolded,
		Rules: []SelectionRule{
			{Action: SelectionInclude, Matcher: SelectionMatchGlob, Pattern: "/photos/**"},
			{Action: SelectionExclude, Matcher: SelectionMatchExact, Pattern: "/photos/private.jpg"},
		},
	})
	paths := []string{"/photos/a.jpg", "/Photos/2026/a.jpg", "/photos/private.jpg", "/other/a.jpg"}
	var group sync.WaitGroup
	for worker := 0; worker < 32; worker++ {
		group.Add(1)
		go func() {
			defer group.Done()
			for iteration := 0; iteration < 500; iteration++ {
				for _, path := range paths {
					decision, err := compiled.Decide(path)
					if err != nil {
						t.Errorf("Decide(%q) error = %v", path, err)
						return
					}
					if path == "/photos/private.jpg" && decision.Included {
						t.Errorf("private path unexpectedly included: %+v", decision)
						return
					}
				}
			}
		}()
	}
	group.Wait()
}

func mustCompileSelection(t *testing.T, definition SelectionDefinition) *CompiledSelection {
	t.Helper()
	compiled, err := CompileSelection(definition)
	if err != nil {
		t.Fatalf("CompileSelection(%+v) error = %v", definition, err)
	}
	return compiled
}

func pointer(value int) *int { return &value }

// The page writes a rule like these for a name that somebody leaves out.
func TestNamesThatStayOut(t *testing.T) {
	t.Parallel()
	compiled := mustCompileSelection(t, SelectionDefinition{
		Name: "Folders", DefaultAction: SelectionInclude, CaseMode: SelectionCaseSensitive,
		Rules: []SelectionRule{
			{Action: SelectionExclude, Matcher: SelectionMatchRegex, Pattern: `(?i).*/Żółty Camera \(1\)(/.*)?`},
			{Action: SelectionExclude, Matcher: SelectionMatchRegex, Pattern: `(?i).*/[^/]*_cover\.jpg(/.*)?`},
		},
	})
	for path, included := range map[string]bool{
		"/Żółty Camera (1)/a.jpg":            false,
		"/2024/Hel/żÓŁTY camera (1)/b/c.jpg": false,
		"/2024/Żółty Camera (12)/a.jpg":      true,
		"/2024/Żółty Camera (1).jpg":         true,
		"/Album_Cover.JPG":                   false,
		"/2024/_cover.jpg":                   false,
		"/2024/my_cover.jpg.png":             true,
	} {
		if decision, err := compiled.Decide(path); err != nil || decision.Included != included {
			t.Errorf("%s comes in: %t, %v", path, decision.Included, err)
		}
	}
}

func TestSelectionLeavesOutFolders(t *testing.T) {
	t.Parallel()
	rule := func(action SelectionAction, matcher SelectionMatcher, pattern string) SelectionRule {
		return SelectionRule{Action: action, Matcher: matcher, Pattern: pattern}
	}
	for name, test := range map[string]struct {
		only  bool // what is chosen, and nothing else
		rules []SelectionRule
		out   []string
		in    []string
	}{
		"everything": {in: []string{"/", "/a"}},
		"nothing":    {only: true, out: []string{"/", "/a"}},
		"without a folder": {rules: []SelectionRule{rule(SelectionExclude, SelectionMatchPrefix, "/a")},
			out: []string{"/a", "/a/b"}, in: []string{"/", "/ab"}},
		"only a folder": {only: true, rules: []SelectionRule{rule(SelectionInclude, SelectionMatchPrefix, "/a/b")},
			out: []string{"/b", "/a/c"}, in: []string{"/", "/a", "/a/b", "/a/b/c"}},
		"a folder in one that is left out": {rules: []SelectionRule{rule(SelectionExclude, SelectionMatchPrefix, "/a"), rule(SelectionInclude, SelectionMatchPrefix, "/a/b")},
			out: []string{"/a/c"}, in: []string{"/a", "/a/b", "/a/b/c"}},
		"left out again": {rules: []SelectionRule{rule(SelectionInclude, SelectionMatchPrefix, "/a/b"), rule(SelectionExclude, SelectionMatchPrefix, "/a")},
			out: []string{"/a", "/a/b"}},
		"some names": {only: true, rules: []SelectionRule{rule(SelectionInclude, SelectionMatchGlob, "/**/*.jpg")}, in: []string{"/", "/a"}},
		"without some names": {rules: []SelectionRule{rule(SelectionExclude, SelectionMatchGlob, "/a/*"), rule(SelectionExclude, SelectionMatchExact, "/a")},
			in: []string{"/a"}},
	} {
		definition := SelectionDefinition{Name: name, DefaultAction: SelectionInclude, CaseMode: SelectionCaseFolded, Rules: test.rules}
		if test.only {
			definition.DefaultAction = SelectionExclude
		}
		selection, err := CompileSelection(definition)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, folder := range test.out {
			if !selection.leavesOut(folder) || !selection.leavesOut(strings.ToUpper(folder)) {
				t.Errorf("%s: %s is not left out", name, folder)
			}
		}
		for _, folder := range test.in {
			if selection.leavesOut(folder) {
				t.Errorf("%s: %s is left out", name, folder)
			}
		}
	}
}
