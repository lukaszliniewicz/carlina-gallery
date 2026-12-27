package derivativepolicy

import (
	"errors"
	"testing"
)

func TestRecommendedDefinitionStaysTheSame(t *testing.T) {
	t.Parallel()
	definition, err := Build(Selection{Mode: SelectionRecommended})
	if err != nil {
		t.Fatal(err)
	}
	const digest = "90044b4c8ad5f71122c4908ef17b6005445d12d95dee91b053571bb3ea58c92d"
	if definition.Digest != digest || definition.Key != "v3-"+digest || definition.Name != "Recommended adaptive" ||
		definition.FallbackKey() != "jpeg" || len(definition.Recipes) != 6 || len(definition.Formats) != 3 || len(definition.Variants) != 18 {
		t.Fatalf("definition = %+v", definition)
	}
	if _, err := Build(Selection{Mode: "advanced"}); !errors.Is(err, ErrInvalidPlan) {
		t.Fatalf("another selection: %v", err)
	}
}
