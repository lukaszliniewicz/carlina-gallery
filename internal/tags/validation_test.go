package tags

import (
	"errors"
	"strings"
	"testing"
)

const (
	testNodeA = "10000000-0000-4000-8000-000000000001"
	testNodeB = "10000000-0000-4000-8000-000000000002"
	testNodeC = "10000000-0000-4000-8000-000000000003"
	testNodeD = "10000000-0000-4000-8000-000000000004"
	testNodeE = "10000000-0000-4000-8000-000000000005"
	testNodeF = "10000000-0000-4000-8000-000000000006"
)

func TestNormalizeLabelAndSlug(t *testing.T) {
	t.Parallel()
	label, err := normalizeLabel("Golden hour")
	if err != nil || label != "Golden hour" {
		t.Fatalf("normalizeLabel() = %q, %v", label, err)
	}
	for _, value := range []string{"", "   ", "bad\nlabel", "Cafe\u0301", strings.Repeat("x", 161)} {
		if _, err := normalizeLabel(value); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("normalizeLabel(%q) error = %v, want ErrInvalidInput", value, err)
		}
	}
}

func TestEveryLabelHasASlugOfItsOwn(t *testing.T) {
	t.Parallel()
	siblings := []TaxonomyNode{
		{ID: "1", ParentID: "a", Label: "Mąka", Slug: "maka"}, {ID: "2", ParentID: "a", Label: "東京", Slug: "tag", Deprecated: true},
		{ID: "3", ParentID: "b", Label: "Golden hour", Slug: "golden-hour"},
	}
	for label, want := range map[string]string{
		"Golden hour": "golden-hour", "Łąka i Żółw": "laka-i-zolw", "Maka": "maka-2", "💥": "tag-2", "東京": "tag-2",
		strings.Repeat("word ", 30): strings.TrimSuffix(strings.Repeat("word-", 14), "-"),
	} {
		if slug, err := slugFor(siblings, "a", "", label); err != nil || slug != want || !slugPattern.MatchString(slug) {
			t.Errorf("%q: %q, %v, want %q", label, slug, err, want)
		}
	}
	if slug, err := slugFor(siblings, "a", "1", "MĄKA"); err != nil || slug != "maka" {
		t.Errorf("a tag keeps its slug: %q, %v", slug, err)
	}
	if _, err := slugFor(siblings, "a", "", "mąka"); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("the same label twice: %v", err)
	}
}

func TestCanonicalNodeIDsAndDigest(t *testing.T) {
	t.Parallel()
	ids, err := canonicalNodeIDs([]string{" " + testNodeB, testNodeA})
	if err != nil || strings.Join(ids, ",") != testNodeA+","+testNodeB {
		t.Fatalf("canonicalNodeIDs() = %v, %v", ids, err)
	}
	if _, err := canonicalNodeIDs([]string{testNodeA, testNodeA}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("duplicate canonicalNodeIDs error = %v, want ErrInvalidInput", err)
	}
	first := tagDigest(UserTagInput{AssetID: testNodeA, RevisionID: testNodeB, ExpectedGeneration: 1, ExpectedTaxonomyGeneration: 1, Operation: TagSet, NodeIDs: ids})
	second := tagDigest(UserTagInput{AssetID: testNodeA, RevisionID: testNodeB, ExpectedGeneration: 1, ExpectedTaxonomyGeneration: 1, Operation: TagSet, NodeIDs: []string{testNodeB, testNodeA}})
	if first == second {
		t.Fatal("tag digest must require canonical node ID ordering")
	}
}

func TestValidateTreeRejectsStructuralViolations(t *testing.T) {
	t.Parallel()
	valid := []TaxonomyNode{
		{ID: testNodeA, Label: "media", Slug: "media", Cardinality: "single"},
		{ID: testNodeB, Label: "subject", Slug: "subject", Cardinality: "multiple"},
		{ID: testNodeC, Label: "scene", Slug: "scene", Cardinality: "multiple"},
		{ID: testNodeD, Label: "activity", Slug: "activity", Cardinality: "multiple"},
		{ID: testNodeE, Label: "visual", Slug: "visual", Cardinality: "multiple"},
		{ID: testNodeF, ParentID: testNodeA, Label: "digital", Slug: "digital", Cardinality: "single"},
	}
	if err := validateTree(valid); err != nil {
		t.Fatalf("validateTree(valid) = %v", err)
	}
	cycle := append([]TaxonomyNode(nil), valid...)
	cycle[0].ParentID = testNodeF
	if err := validateTree(cycle); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("validateTree(cycle) = %v, want ErrInvalidInput", err)
	}
	duplicate := append([]TaxonomyNode(nil), valid...)
	duplicate[5].ParentID, duplicate[5].Slug = testNodeB, "subject"
	duplicate = append(duplicate, TaxonomyNode{ID: "10000000-0000-4000-8000-000000000007", ParentID: testNodeB, Label: "Subject other", Slug: "subject", Cardinality: "multiple"})
	if err := validateTree(duplicate); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("validateTree(duplicate active sibling) = %v, want ErrInvalidInput", err)
	}
}

func TestValidateStableCardinalityTransitionRejectsMoveAndRestore(t *testing.T) {
	t.Parallel()
	previous := []TaxonomyNode{{ID: testNodeA, Cardinality: "multiple"}, {ID: testNodeB, Cardinality: "single"}}
	if err := validateStableCardinalityTransition(previous, []TaxonomyNode{{ID: testNodeA, Cardinality: "multiple"}, {ID: testNodeB, Cardinality: "single"}, {ID: testNodeC, Cardinality: "multiple"}}); err != nil {
		t.Fatalf("equal cardinality transition = %v", err)
	}
	for _, name := range []string{"move", "restore"} {
		if err := validateStableCardinalityTransition(previous, []TaxonomyNode{{ID: testNodeA, Cardinality: "single"}, {ID: testNodeB, Cardinality: "single"}}); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("%s changed stable cardinality error = %v, want ErrInvalidInput", name, err)
		}
	}
}
