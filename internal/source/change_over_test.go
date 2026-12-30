package source

import (
	"errors"
	"strings"
	"testing"
)

func TestChangeOverPath(t *testing.T) {
	for _, test := range []struct {
		oldRoot, newRoot, place, want string
	}{
		{"/", "/", "/a.jpg", "/a.jpg"},
		{"/", "/sub", "/a.jpg", "/sub/a.jpg"},
		{"/", "/sub", "/", "/sub"},
		{"/Photos", "/", "/Photos/a.jpg", "/a.jpg"},
		{"/Photos", "/", "/Photos/folder/a.jpg", "/folder/a.jpg"},
		{"/Photos", "/", "/Photos", "/"},
		{"/Photos", "/sub", "/Photos/a.jpg", "/sub/a.jpg"},
		{"/Photos", "/sub", "/Photos", "/sub"},
		{"", "/", "", ""},
	} {
		got, err := changeOverPath(test.oldRoot, test.newRoot, test.place)
		if err != nil || got != test.want {
			t.Errorf("changeOverPath(%q, %q, %q) = %q, %v; want %q", test.oldRoot, test.newRoot, test.place, got, err, test.want)
		}
	}
	for _, place := range []string{"/Other/a.jpg", "/Photos-old/a.jpg"} {
		if _, err := changeOverPath("/Photos", "/", place); !errors.Is(err, ErrConflict) {
			t.Errorf("changeOverPath of %q = %v, want conflict", place, err)
		}
	}
}

func TestUsableLocalObjectPath(t *testing.T) {
	for place, want := range map[string]bool{
		"/a.jpg":                        true,
		"/folder/a.jpg":                 true,
		"/folder/sub/a.jpg":             true,
		"/.carlina-trash/a.jpg":         false,
		"/folder/.carlina-trash/a":      false,
		"/folder\\a.jpg":                false,
		"/a//b.jpg":                     false,
		"/a/../b.jpg":                   false,
		"/a\nb.jpg":                     false,
		"/" + strings.Repeat("a", 2048): false,
	} {
		if got := usableLocalObjectPath(place); got != want {
			t.Errorf("usableLocalObjectPath(%q) = %t, want %t", place, got, want)
		}
	}
}
