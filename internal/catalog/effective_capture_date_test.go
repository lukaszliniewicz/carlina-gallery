package catalog

import (
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/capturedate"
)

func TestEffectiveCaptureSelectorAliasesSharedAuthority(t *testing.T) {
	t.Parallel()
	if effectiveCaptureDateSelectorVersion != capturedate.EffectiveSelectorVersion {
		t.Fatalf("catalog selector version = %q, shared = %q", effectiveCaptureDateSelectorVersion, capturedate.EffectiveSelectorVersion)
	}
	if effectiveCaptureDateSelectorSQL != capturedate.EffectiveSelectorSQL {
		t.Fatal("catalog effective capture selector forked from shared authority")
	}
}
