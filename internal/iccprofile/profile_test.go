package iccprofile

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func TestSystemCandidatesAreExactAndDefensive(t *testing.T) {
	first := SystemCandidates()
	want := []string{
		"/usr/share/color/icc/ghostscript/srgb.icc",
		"/usr/share/color/icc/colord/sRGB.icc",
		"/usr/share/color/icc/sRGB.icc",
		"/usr/local/share/color/icc/sRGB.icc",
	}
	if len(first) != len(want) {
		t.Fatalf("candidate count = %d, want %d", len(first), len(want))
	}
	for index := range want {
		if first[index] != want[index] {
			t.Fatalf("candidate %d = %q, want %q", index, first[index], want[index])
		}
	}
	first[0] = "private"
	second := SystemCandidates()
	if second[0] != want[0] {
		t.Fatalf("candidate accessor exposed mutable storage: %q", second[0])
	}
}

func TestValidateReturnsDeclaredCopyAndRejectsInvalidStructure(t *testing.T) {
	profile := testProfile()
	input := append(append([]byte(nil), profile...), []byte("ignored trailing bytes")...)
	validated, err := Validate(input)
	if err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	if !bytes.Equal(validated, profile) {
		t.Fatalf("validated bytes = %d, want %d", len(validated), len(profile))
	}
	input[36] = 'x'
	if !bytes.Equal(validated, profile) {
		t.Fatal("validated result aliases input")
	}
	validated[36] = 'y'
	if profile[36] != 'a' {
		t.Fatal("validated result aliases profile fixture")
	}
	if input[36] != 'x' {
		t.Fatal("validated result aliases input after result mutation")
	}

	invalid := [][]byte{
		make([]byte, 127),
		func() []byte { value := testProfile(); binary.BigEndian.PutUint32(value[:4], 127); return value }(),
		func() []byte { value := testProfile(); binary.BigEndian.PutUint32(value[:4], 129); return value }(),
		func() []byte { value := testProfile(); copy(value[36:40], "nope"); return value }(),
		make([]byte, MaxProfileBytes+1),
	}
	for index, value := range invalid {
		if _, err := Validate(value); err == nil {
			t.Errorf("Validate(invalid %d) error = nil", index)
		}
	}
}

func testProfile() []byte {
	profile := make([]byte, 128)
	binary.BigEndian.PutUint32(profile[:4], uint32(len(profile)))
	copy(profile[36:40], "acsp")
	return profile
}
