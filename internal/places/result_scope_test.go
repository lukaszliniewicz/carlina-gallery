package places

import (
	"errors"
	"testing"
)

func TestResultScopeBoundsAreViewportCompatibleAndAntimeridianSafe(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		in   Bounds
		ok   bool
	}{
		{"ordinary", Bounds{West: 19, South: 49, East: 21, North: 51}, true},
		{"antimeridian", Bounds{West: 170, South: -10, East: -170, North: 10}, true},
		{"equal longitude", Bounds{West: 1, South: 0, East: 1, North: 2}, false},
		{"polar overflow", Bounds{West: -10, South: -86, East: 10, North: 2}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := normalizeResultBounds(test.in)
			if (err == nil) != test.ok {
				t.Fatalf("normalizeResultBounds() error = %v", err)
			}
			if err == nil && got != test.in {
				t.Fatalf("normalized bounds = %#v, want %#v", got, test.in)
			}
		})
	}
}

func TestResultScopeActorsAndHandlesAreStrict(t *testing.T) {
	t.Parallel()
	actor := ResultActor{UserID: "0dff8b99-590b-420d-97e1-17b44721567f", SessionID: "1dff8b99-590b-420d-97e1-17b44721567f"}
	if _, err := normalizeResultActor(actor); err != nil {
		t.Fatal(err)
	}
	if _, err := normalizeResultActor(ResultActor{UserID: actor.UserID, SessionID: "not-a-uuid"}); err == nil {
		t.Fatal("malformed session was accepted")
	}
	if !validResultID(actor.UserID) || validResultID("{"+actor.UserID+"}") {
		t.Fatal("result handle validation is not strict")
	}
	if !errors.Is(ErrResultScopeUnavailable, ErrResultScopeUnavailable) {
		t.Fatal("opaque sentinel changed")
	}
}

func TestResultSelectorDigestDoesNotCollapseDistinctSelectors(t *testing.T) {
	t.Parallel()
	first := resultSelectorDigest(Bounds{West: 19, South: 49, East: 21, North: 51}, 5)
	second := resultSelectorDigest(Bounds{West: 19.1, South: 49, East: 21, North: 51}, 5)
	if len(first) != 64 || first == second {
		t.Fatalf("selector digest = %q, %q", first, second)
	}
}
