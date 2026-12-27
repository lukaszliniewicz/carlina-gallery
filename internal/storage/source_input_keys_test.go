package storage

import (
	"strings"
	"testing"
)

func TestSourceInputObjectKeyConfinesCleanupToOneAcquisition(t *testing.T) {
	first := "11111111-1111-4111-8111-111111111111"
	second := "22222222-2222-4222-8222-222222222222"
	firstKey, err := SourceInputObjectKey(first)
	if err != nil || firstKey != "inputs/"+first+"/original" {
		t.Fatalf("first input key = %q, %v", firstKey, err)
	}
	secondKey, err := SourceInputObjectKey(second)
	if err != nil || firstKey == secondKey {
		t.Fatalf("separate acquisition key = %q, %v", secondKey, err)
	}
	for _, inputID := range []string{"", "../originals", first + "/../cache", " " + first, "not-a-uuid"} {
		key, err := SourceInputObjectKey(inputID)
		if err == nil || key != "" || strings.Contains(err.Error(), inputID) && inputID != "" {
			t.Fatalf("invalid input ID returned a key or disclosed input: %q, %v", key, err)
		}
	}
	if key, err := SourceInputObjectKey("aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"); err != nil || key == "" {
		t.Fatalf("hexadecimal UUID rejected: %q, %v", key, err)
	}
	if key, err := SourceInputObjectKey("AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA"); err == nil || key != "" {
		t.Fatalf("noncanonical uppercase UUID accepted: %q, %v", key, err)
	}
}

func TestSourceWitnessKeyRejectsPhysicalOrNoncanonicalIdentity(t *testing.T) {
	library := "11111111-1111-4111-8111-111111111111"
	digest := strings.Repeat("a", 64)
	key, err := SourceWitnessKey(library, digest)
	if err != nil || key != "sources/"+library+"/"+digest || strings.HasPrefix(key, "inputs/") {
		t.Fatalf("logical source identity = %q, %v", key, err)
	}
	for _, candidate := range []string{"", strings.Repeat("a", 63), strings.Repeat("A", 64), strings.Repeat("z", 64), "../" + digest} {
		if key, err := SourceWitnessKey(library, candidate); err == nil || key != "" {
			t.Fatal("source witness accepted malformed content identity")
		}
	}
	if key, err := SourceWitnessKey("../"+library, digest); err == nil || key != "" {
		t.Fatal("source witness accepted a path as library identity")
	}
}
