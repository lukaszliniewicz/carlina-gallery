package api

import (
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

// While photos come in, the number that somebody was shown can be smaller by now.
func TestAFolderOnlyGoesWithANumberThatWasShown(t *testing.T) {
	t.Parallel()
	for expected, goes := range map[int]bool{5: true, 4: true, 6: false, -1: false} {
		dependencies := mcpDependencies(identity.ScopeImport)
		folders := someFolders()
		folders.grants[0].Status.Waiting = 3
		dependencies.Sources = folders
		text, _, _ := use(t, connect(t, New(dependencies), authTestKey), "change_folder", map[string]any{"folder": authTestUUID(9), "do": "remove", "expected": expected})
		if strings.Contains(text, "have left the gallery") != goes || strings.Contains(text, "Nothing has changed yet") == goes {
			t.Errorf("with %d: %s", expected, text)
		}
	}
}
