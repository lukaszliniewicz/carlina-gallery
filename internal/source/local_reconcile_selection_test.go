package source

import (
	"errors"
	"testing"
)

func TestLocalSelectionPathIsSelectedDescendantRelative(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		selected, inventory, want string
	}{
		{"/", "/2026/Trips/a.jpg", "/2026/Trips/a.jpg"},
		{"/2026/Trips", "/2026/Trips", "/"},
		{"/2026/Trips", "/2026/Trips/a.jpg", "/a.jpg"},
		{"/2026/Trips", "/2026/Trips/raw/a.nef", "/raw/a.nef"},
	} {
		got, err := localSelectionPath(test.selected, test.inventory)
		if err != nil || got != test.want {
			t.Errorf("localSelectionPath(%q, %q) = %q, %v; want %q", test.selected, test.inventory, got, err, test.want)
		}
	}
	for _, test := range [][2]string{{"/2026/Trips", "/2026/Other/a.jpg"}, {"/2026/Trips", "/2026/TripsElse/a.jpg"}} {
		if _, err := localSelectionPath(test[0], test[1]); !errors.Is(err, ErrLocalUnsafe) {
			t.Errorf("localSelectionPath(%q, %q) error=%v, want ErrLocalUnsafe", test[0], test[1], err)
		}
	}
}

func TestDAVSelectionPathDoesNotRequireLocalRootPath(t *testing.T) {
	t.Parallel()
	path, err := selectionRelativePath(selectionAuthorization{Kind: "nextcloud_dav", RootPath: "/Photos"}, "/Photos/Trips/a.jpg")
	if err != nil || path != "/Trips/a.jpg" {
		t.Fatalf("selectionRelativePath(DAV) = %q, %v", path, err)
	}
}
