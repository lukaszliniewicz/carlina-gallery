package identity

import (
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalogpredicate"
)

func TestPrivateMapFilterRetainsTextSelectorVersionAndLiteralTerms(t *testing.T) {
	t.Parallel()
	libraries := []string{"00000000-0000-4000-8000-000000000101"}
	filter := catalogpredicate.Filter{TextTerms: []string{"日本語", "100%_done"}}
	selector := catalogpredicate.Selector{Version: catalogpredicate.TextSelectorVersion, Scalar: &filter}
	document, digest, _, normalized, err := canonicalMapFilterDocument(libraries, selector)
	if err != nil || normalized.Version != catalogpredicate.TextSelectorVersion || !strings.Contains(string(document), `"text_terms"`) {
		t.Fatalf("private map text selector = %s, %v", document, err)
	}
	decodedLibraries, decoded, err := decodeStoredMapFilterDocument(document)
	if err != nil || len(decodedLibraries) != 1 || decoded.Digest() != selector.Digest() || strings.Join(decoded.Scalar.TextTerms, "|") != "日本語|100%_done" {
		t.Fatalf("stored map text selector = %+v, %v", decoded, err)
	}
	_, restoredDigest, _, _, err := canonicalMapFilterDocument(decodedLibraries, decoded)
	if err != nil || restoredDigest != digest {
		t.Fatalf("restored semantic digest changed: %v", err)
	}
	filter.TextTerms = nil
	filter.FilenameTerms = []string{"日本語", "100%_done"}
	_, filenameDigest, _, _, err := canonicalMapFilterDocument(libraries, catalogpredicate.Selector{Version: catalogpredicate.SelectorVersion, Scalar: &filter})
	if err != nil || filenameDigest == digest {
		t.Fatalf("filename and text map token domains collide: %v", err)
	}
}

func TestPrivateMapFilterRetainsAnalysisSelector9(t *testing.T) {
	t.Parallel()
	libraries := []string{"00000000-0000-4000-8000-000000000101"}
	filter := catalogpredicate.Filter{AnalysisTagNodeIDs: []string{libraries[0]}, TextTerms: []string{"needle"}}
	selector := catalogpredicate.Selector{Version: catalogpredicate.AnalysisTagSelectorVersion, Scalar: &filter}
	document, digest, _, _, err := canonicalMapFilterDocument(libraries, selector)
	if err != nil {
		t.Fatal(err)
	}
	decodedLibraries, decoded, err := decodeStoredMapFilterDocument(document)
	if err != nil || decoded.Version != 9 || !decoded.Scalar.HasAnalysisTagPredicates() {
		t.Fatalf("stored AI=%+v %v", decoded, err)
	}
	_, restored, _, _, err := canonicalMapFilterDocument(decodedLibraries, decoded)
	if err != nil || restored != digest {
		t.Fatalf("AI digest changed %v", err)
	}
	filter.AnalysisTagNodeIDs = nil
	_, old, _, _, err := canonicalMapFilterDocument(libraries, catalogpredicate.Selector{Version: 8, Scalar: &filter})
	if err != nil || old == digest {
		t.Fatalf("AI/text identity collision %v", err)
	}
}
