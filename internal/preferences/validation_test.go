package preferences

import "testing"

const (
	testUUID     = "10000000-0000-4000-8000-000000000037"
	testRevision = "20000000-0000-4000-8000-000000000037"
)

func TestNormalizeInputOperationShapes(t *testing.T) {
	t.Parallel()
	rating := 4
	for _, test := range []struct {
		name string
		in   PreferenceInput
		want bool
	}{
		{"favorite", PreferenceInput{AssetID: testUUID, ExpectedRevisionID: testRevision, ExpectedGeneration: 0, Operation: Set, Favorite: true, IdempotencyKey: "one"}, true},
		{"rating", PreferenceInput{AssetID: testUUID, ExpectedRevisionID: testRevision, ExpectedGeneration: 0, Operation: Set, Rating: &rating, IdempotencyKey: "two"}, true},
		{"clear", PreferenceInput{AssetID: testUUID, ExpectedRevisionID: testRevision, ExpectedGeneration: 0, Operation: Clear, IdempotencyKey: "three"}, true},
		{"empty set", PreferenceInput{AssetID: testUUID, ExpectedRevisionID: testRevision, ExpectedGeneration: 0, Operation: Set, IdempotencyKey: "four"}, false},
		{"clear value", PreferenceInput{AssetID: testUUID, ExpectedRevisionID: testRevision, ExpectedGeneration: 0, Operation: Clear, Favorite: true, IdempotencyKey: "five"}, false},
		{"restore missing target", PreferenceInput{AssetID: testUUID, ExpectedRevisionID: testRevision, ExpectedGeneration: 0, Operation: Restore, IdempotencyKey: "six"}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := normalizeInput(&test.in); (err == nil) != test.want {
				t.Fatalf("normalizeInput() error = %v, want success=%t", err, test.want)
			}
		})
	}
}

func TestPreferenceDigestBindsCompleteSnapshot(t *testing.T) {
	t.Parallel()
	rating := 3
	input := PreferenceInput{AssetID: testUUID, ExpectedRevisionID: testRevision, ExpectedGeneration: 2, Operation: Set, Favorite: true, Rating: &rating}
	digest := preferenceDigest(input)
	input.Favorite = false
	if preferenceDigest(input) == digest {
		t.Fatal("preferenceDigest() did not bind favorite")
	}
	input.Favorite = true
	input.ExpectedGeneration++
	if preferenceDigest(input) == digest {
		t.Fatal("preferenceDigest() did not bind generation")
	}
}
