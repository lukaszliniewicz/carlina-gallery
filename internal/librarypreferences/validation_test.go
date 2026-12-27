package librarypreferences

import "testing"

func TestNormalizeInputAndDigestBindLibraryCommand(t *testing.T) {
	asset := "11111111-1111-4111-8111-111111111111"
	revision := "22222222-2222-4222-8222-222222222222"
	rating := 4
	in := PreferenceInput{AssetID: asset, ExpectedRevisionID: revision, Operation: Set, Favorite: true, Rating: &rating, IdempotencyKey: "stable-key"}
	if err := normalizeInput(&in); err != nil {
		t.Fatalf("normalizeInput() = %v", err)
	}
	digest := preferenceDigest(in)
	rating = 5
	if preferenceDigest(in) == digest {
		t.Fatal("preference digest did not bind rating")
	}
	in.Operation = Clear
	in.Favorite = false
	in.Rating = nil
	if err := normalizeInput(&in); err != nil {
		t.Fatalf("clear normalizeInput() = %v", err)
	}
	in.IdempotencyKey = " "
	if err := normalizeInput(&in); err == nil {
		t.Fatal("empty idempotency key was accepted")
	}
}
