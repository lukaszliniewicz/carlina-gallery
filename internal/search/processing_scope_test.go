package search

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestNormalizeProcessingSourceEnrollment(t *testing.T) {
	request := CreateRunRequest{LibraryID: "00000000-0000-4000-8000-000000000001", SpaceID: "00000000-0000-4000-8000-000000000002", CreatedBy: "00000000-0000-4000-8000-000000000003"}
	normalized, err := normalizeCreateRun(request)
	if err != nil || normalized.SourceBindingIDs != nil || normalized.AllowManaged {
		t.Fatalf("default enrollment=%+v %v", normalized, err)
	}
	request.SourceBindingIDs = []string{}
	normalized, err = normalizeCreateRun(request)
	if err != nil || normalized.SourceBindingIDs == nil {
		t.Fatalf("explicit empty enrollment lost: %+v %v", normalized, err)
	}
	a, b := "00000000-0000-4000-8000-00000000000a", "00000000-0000-4000-8000-00000000000b"
	request.SourceBindingIDs = []string{strings.ToUpper(b), a}
	normalized, err = normalizeCreateRun(request)
	if err != nil || !reflect.DeepEqual(normalized.SourceBindingIDs, []string{a, b}) {
		t.Fatalf("canonical enrollment=%+v %v", normalized, err)
	}
	for _, ids := range [][]string{{a, a}, {a, "invalid"}, make([]string, 257)} {
		request.SourceBindingIDs = ids
		if _, err := normalizeCreateRun(request); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("invalid enrollment accepted: %v", err)
		}
	}
}

func TestDisclosureCannotBeOmittedForNonOpenCLIP(t *testing.T) {
	for _, kind := range []ProviderKind{ProviderVertex, ProviderLlamaCPP, ProviderOpenAIMultimodal} {
		definition, err := normalizeProviderDefinition(ProviderDefinition{Key: "synthetic", Kind: kind, DisplayName: "Synthetic", ConfigDigest: strings.Repeat("a", 64)})
		if err != nil || !definition.RequiresDisclosure {
			t.Fatalf("%s accepted missing disclosure: %+v %v", kind, definition, err)
		}
	}
}
