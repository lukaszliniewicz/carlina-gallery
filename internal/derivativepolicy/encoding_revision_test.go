package derivativepolicy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const encodingRevisionTestdata = "testdata/encoding-revision"

var frozenEncodingRevisionHashes = map[string]string{
	"frozen-v3-recommended.json":       "1b82d92f77ebc8c417ba120d444ad29cf92e9dff5afeeeff0709c57d9c08a5ff",
	"frozen-v3-advanced-balanced.json": "cff42029188058e374ad461f089689261ee84f97a69c8ba5e4c4d7f9f6c8800a",
	"frozen-v3-advanced-maximum.json":  "ba502b6e2f5f4386396b639779fa83052826c32efe028a3a98b4fe1ab56e5b8e",
	"frozen-v2-recommended.json":       "6f688c9048b92c0e0c04964acb3c55bb6a58b75ff09bf6f8abfdf55b93a31ce1",
	"frozen-v2-advanced-balanced.json": "e074473964369a6c816e00213c47e2afb379e2d3ec2c28f9dc3baa93fb3892bb",
}

func readFrozenCanonical(t *testing.T, name string) []byte {
	t.Helper()
	contents, err := os.ReadFile(filepath.Join(encodingRevisionTestdata, name))
	if err != nil {
		t.Fatalf("read frozen canonical bytes: %v", err)
	}
	digest := sha256.Sum256(contents)
	if got, want := hex.EncodeToString(digest[:]), frozenEncodingRevisionHashes[name]; got != want {
		t.Fatalf("frozen %s SHA-256 = %s, want %s", name, got, want)
	}
	return contents
}

func storedV3InputForCanonical(t *testing.T, contents []byte) StoredV3Input {
	t.Helper()
	var canonical canonicalDefinition
	if err := json.Unmarshal(contents, &canonical); err != nil {
		t.Fatalf("decode V3 canonical test input: %v", err)
	}
	digest := sha256.Sum256(contents)
	digestText := hex.EncodeToString(digest[:])
	return StoredV3Input{
		RootVersion: canonical.Version, RootPolicyID: "policy-v3-test", RootDefinitionDigest: digestText,
		SidecarPolicyID: "policy-v3-test", SelectionMode: string(canonical.Mode),
		PreferredFormat: string(canonical.PreferredFormat), CatalogueFormat: string(canonical.CatalogueFormat),
		JPEGCompatibility: string(canonical.JPEGCompatibility), FallbackFormats: strings.Join(canonical.FallbackFormats, ","),
		Quality: string(canonical.Quality), CanonicalDefinition: string(contents), SidecarDigest: digestText,
	}
}

func storedV2InputForCanonical(t *testing.T, contents []byte) StoredV2Input {
	t.Helper()
	var canonical canonicalDefinitionV2
	if err := json.Unmarshal(contents, &canonical); err != nil {
		t.Fatalf("decode V2 canonical test input: %v", err)
	}
	digest := sha256.Sum256(contents)
	digestText := hex.EncodeToString(digest[:])
	return StoredV2Input{
		RootVersion: canonical.Version, RootPolicyID: "policy-v2-test", RootDefinitionDigest: digestText,
		SidecarPolicyID: "policy-v2-test", SelectionMode: string(canonical.Mode),
		PreferredFormat: string(canonical.PreferredFormat), CatalogueFormat: string(canonical.CatalogueFormat),
		JPEGCompatibility: string(canonical.JPEGCompatibility), PrewarmBrowsing: canonical.PrewarmBrowsing,
		PrewarmFullScreen: canonical.PrewarmFullScreen, FallbackFormats: strings.Join(canonical.FallbackFormats, ","),
		Quality: string(canonical.Quality), CanonicalDefinition: string(contents), SidecarDigest: digestText,
	}
}

func canonicalEffort(t *testing.T, formats []canonicalFormat, key OutputFormat) int {
	t.Helper()
	for _, format := range formats {
		if format.Key == key {
			if format.Effort == nil {
				t.Fatalf("canonical %s format lacks effort", key)
			}
			return *format.Effort
		}
	}
	t.Fatalf("canonical %s format is missing", key)
	return 0
}

func definitionEffort(t *testing.T, formats []FormatSpec, key OutputFormat) (quality, effort int, hasEffort bool) {
	t.Helper()
	for _, format := range formats {
		if format.Key == key {
			return format.Quality, format.Effort, format.HasEffort
		}
	}
	t.Fatalf("definition %s format is missing", key)
	return 0, 0, false
}

func setCanonicalEffort(t *testing.T, canonical *canonicalDefinition, key OutputFormat, effort int) {
	t.Helper()
	for index := range canonical.Formats {
		if canonical.Formats[index].Key == key {
			canonical.Formats[index].Effort = new(int)
			*canonical.Formats[index].Effort = effort
			return
		}
	}
	t.Fatalf("canonical %s format is missing", key)
}

func rewriteCanonical(t *testing.T, contents []byte, mutate func(*canonicalDefinition)) []byte {
	t.Helper()
	var canonical canonicalDefinition
	if err := json.Unmarshal(contents, &canonical); err != nil {
		t.Fatalf("decode canonical bytes for mutation: %v", err)
	}
	mutate(&canonical)
	rewritten, err := json.Marshal(canonical)
	if err != nil {
		t.Fatalf("marshal mutated canonical bytes: %v", err)
	}
	return rewritten
}

func appendCanonicalField(t *testing.T, contents []byte, field string) []byte {
	t.Helper()
	if len(contents) == 0 || contents[len(contents)-1] != '}' {
		t.Fatal("canonical test input does not end with an object")
	}
	result := append([]byte(nil), contents[:len(contents)-1]...)
	result = append(result, ',')
	result = append(result, field...)
	return append(result, '}')
}

func TestFrozenV2AndV3DefinitionsRemainCanonicalAndStored(t *testing.T) {
	v3Cases := []struct {
		name       string
		avifEffort int
	}{
		{name: "frozen-v3-recommended.json", avifEffort: 6},
		{name: "frozen-v3-advanced-balanced.json", avifEffort: 6},
		{name: "frozen-v3-advanced-maximum.json", avifEffort: 8},
	}
	for _, test := range v3Cases {
		t.Run(test.name, func(t *testing.T) {
			contents := readFrozenCanonical(t, test.name)
			got, err := ValidateStoredV3(storedV3InputForCanonical(t, contents))
			if err != nil {
				t.Fatalf("ValidateStoredV3(frozen) error = %v", err)
			}
			if !bytes.Equal(got.CanonicalJSON, contents) || got.Digest != frozenEncodingRevisionHashes[test.name] ||
				got.Digest != strings.TrimPrefix(got.Key, "v3-") ||
				canonicalDefinitionEffort(t, got.CanonicalJSON, FormatAVIF) != test.avifEffort {
				t.Fatalf("frozen V3 definition changed: digest=%s key=%s", got.Digest, got.Key)
			}
		})
	}

	v2Cases := []struct {
		name string
	}{
		{name: "frozen-v2-recommended.json"},
		{name: "frozen-v2-advanced-balanced.json"},
	}
	for _, test := range v2Cases {
		t.Run(test.name, func(t *testing.T) {
			contents := readFrozenCanonical(t, test.name)
			got, err := ValidateStoredV2(storedV2InputForCanonical(t, contents))
			if err != nil {
				t.Fatalf("ValidateStoredV2(frozen) error = %v", err)
			}
			if !bytes.Equal(got.CanonicalJSON, contents) || got.Digest != frozenEncodingRevisionHashes[test.name] ||
				canonicalV2Effort(t, got.CanonicalJSON, FormatAVIF) != 6 {
				t.Fatalf("frozen V2 definition changed: digest=%s key=%s", got.Digest, got.Key)
			}
		})
	}
}

func canonicalDefinitionEffort(t *testing.T, contents []byte, key OutputFormat) int {
	t.Helper()
	var canonical canonicalDefinition
	if err := json.Unmarshal(contents, &canonical); err != nil {
		t.Fatalf("decode V3 definition: %v", err)
	}
	return canonicalEffort(t, canonical.Formats, key)
}

func canonicalV2Effort(t *testing.T, contents []byte, key OutputFormat) int {
	t.Helper()
	var canonical canonicalDefinitionV2
	if err := json.Unmarshal(contents, &canonical); err != nil {
		t.Fatalf("decode V2 definition: %v", err)
	}
	return canonicalEffort(t, canonical.Formats, key)
}

func TestBalancedV3BuildChangesOnlyAVIFeffortAndRevision(t *testing.T) {
	cases := []struct {
		name       string
		selection  Selection
		frozenName string
	}{
		{
			name: "recommended", selection: Selection{Mode: SelectionRecommended},
			frozenName: "frozen-v3-recommended.json",
		},
		{
			name: "advanced balanced",
			selection: Selection{
				Mode: SelectionAdvanced, PreferredFormat: FormatJXL, JPEGCompatibility: JPEGOnDemand,
				FallbackFormats: []OutputFormat{FormatJPEG}, Quality: QualityBalanced,
			},
			frozenName: "frozen-v3-advanced-balanced.json",
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			frozen := readFrozenCanonical(t, test.frozenName)
			definition, err := Build(test.selection)
			if err != nil {
				t.Fatalf("Build() error = %v", err)
			}
			if definition.Digest == frozenEncodingRevisionHashes[test.frozenName] ||
				definition.Digest != hex.EncodeToString(sha256Sum(definition.CanonicalJSON)) ||
				definition.Key != "v3-"+definition.Digest {
				t.Fatalf("new balanced V3 identity did not change canonically: %+v", definition)
			}
			quality, effort, hasEffort := definitionEffort(t, definition.Formats, FormatAVIF)
			if quality != 55 || effort != 4 || !hasEffort {
				t.Fatalf("new balanced AVIF format = quality %d effort %d hasEffort %t", quality, effort, hasEffort)
			}

			var expected canonicalDefinition
			if err := json.Unmarshal(frozen, &expected); err != nil {
				t.Fatalf("decode frozen definition: %v", err)
			}
			if canonicalEffort(t, expected.Formats, FormatAVIF) != 6 {
				t.Fatal("frozen balanced AVIF effort is not 6")
			}
			expected.EncodingRevision = encodingRevisionAVIFBalancedEffort4
			setCanonicalEffort(t, &expected, FormatAVIF, 4)
			want, err := json.Marshal(expected)
			if err != nil {
				t.Fatalf("marshal frozen definition with permitted revision: %v", err)
			}
			if !bytes.Equal(definition.CanonicalJSON, want) {
				t.Fatal("new canonical bytes changed fields beyond the AVIF effort and appended encoding revision")
			}
			var actual canonicalDefinition
			if err := json.Unmarshal(definition.CanonicalJSON, &actual); err != nil {
				t.Fatalf("decode new canonical definition: %v", err)
			}
			if !reflect.DeepEqual(actual, expected) {
				t.Fatal("new geometry, variant, render-contract, or non-AVIF fields differ from the frozen definition")
			}

			legacy, err := ValidateStoredV3(storedV3InputForCanonical(t, frozen))
			if err != nil {
				t.Fatalf("legacy balanced V3 witness was not retained: %v", err)
			}
			current, err := ValidateStoredV3(storedV3InputForCanonical(t, definition.CanonicalJSON))
			if err != nil {
				t.Fatalf("current balanced V3 witness was not accepted: %v", err)
			}
			if legacy.Digest == current.Digest ||
				canonicalDefinitionEffort(t, legacy.CanonicalJSON, FormatAVIF) != 6 ||
				canonicalDefinitionEffort(t, current.CanonicalJSON, FormatAVIF) != 4 {
				t.Fatal("legacy and current balanced V3 definitions did not coexist with their own AVIF effort")
			}
		})
	}
}

func sha256Sum(contents []byte) []byte {
	digest := sha256.Sum256(contents)
	return digest[:]
}

func TestMaximumV3BuildRemainsByteIdenticalToFrozenCanonical(t *testing.T) {
	frozen := readFrozenCanonical(t, "frozen-v3-advanced-maximum.json")
	selection := Selection{
		Mode: SelectionAdvanced, PreferredFormat: FormatJXL, JPEGCompatibility: JPEGOnDemand,
		FallbackFormats: []OutputFormat{FormatJPEG}, Quality: QualityMaximum,
	}
	definition, err := Build(selection)
	if err != nil {
		t.Fatalf("Build(maximum) error = %v", err)
	}
	if !bytes.Equal(definition.CanonicalJSON, frozen) || definition.Digest != frozenEncodingRevisionHashes["frozen-v3-advanced-maximum.json"] {
		t.Fatal("maximum V3 canonical bytes or digest changed")
	}
	if quality, effort, hasEffort := definitionEffort(t, definition.Formats, FormatAVIF); quality != 70 || effort != 8 || !hasEffort {
		t.Fatalf("maximum AVIF format = quality %d effort %d hasEffort %t", quality, effort, hasEffort)
	}
}

func TestStoredV3RejectsRevisionAndCanonicalHybrids(t *testing.T) {
	balanced := Selection{
		Mode: SelectionAdvanced, PreferredFormat: FormatJXL, JPEGCompatibility: JPEGOnDemand,
		FallbackFormats: []OutputFormat{FormatJPEG}, Quality: QualityBalanced,
	}
	current, err := Build(balanced)
	if err != nil {
		t.Fatalf("Build(balanced) error = %v", err)
	}
	currentBytes := current.CanonicalJSON
	legacyBytes := readFrozenCanonical(t, "frozen-v3-advanced-balanced.json")
	maximumBytes := readFrozenCanonical(t, "frozen-v3-advanced-maximum.json")

	unknownRevision := rewriteCanonical(t, currentBytes, func(value *canonicalDefinition) {
		value.EncodingRevision = "future-revision"
	})
	maximumWithMarker := rewriteCanonical(t, maximumBytes, func(value *canonicalDefinition) {
		value.EncodingRevision = encodingRevisionAVIFBalancedEffort4
	})
	markerWithLegacyEffort := rewriteCanonical(t, currentBytes, func(value *canonicalDefinition) {
		setCanonicalEffort(t, value, FormatAVIF, 6)
	})
	currentEffortWithoutMarker := rewriteCanonical(t, currentBytes, func(value *canonicalDefinition) {
		value.EncodingRevision = ""
	})
	legacyEffortFour := rewriteCanonical(t, legacyBytes, func(value *canonicalDefinition) {
		setCanonicalEffort(t, value, FormatAVIF, 4)
	})
	emptyRevision := appendCanonicalField(t, legacyBytes, "\"encoding_revision\":\"\"")
	unknownCanonicalField := appendCanonicalField(t, legacyBytes, "\"unknown\":true")
	whitespace := append(append([]byte(nil), legacyBytes...), ' ')

	marker := []byte("\"encoding_revision\":\"" + encodingRevisionAVIFBalancedEffort4 + "\"")
	duplicateMarker := bytes.Replace(
		currentBytes, marker, append(append([]byte(nil), marker...), []byte(","+string(marker))...), 1,
	)
	if bytes.Equal(duplicateMarker, currentBytes) {
		t.Fatal("could not construct duplicate encoding revision field")
	}

	for _, test := range []struct {
		name      string
		canonical []byte
	}{
		{name: "unknown revision", canonical: unknownRevision},
		{name: "revision at maximum quality", canonical: maximumWithMarker},
		{name: "revision with legacy AVIF effort", canonical: markerWithLegacyEffort},
		{name: "new AVIF effort without revision", canonical: currentEffortWithoutMarker},
		{name: "legacy AVIF effort four", canonical: legacyEffortFour},
		{name: "explicit empty revision", canonical: emptyRevision},
		{name: "duplicate revision fields", canonical: duplicateMarker},
		{name: "unknown canonical field", canonical: unknownCanonicalField},
		{name: "noncanonical whitespace", canonical: whitespace},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := storedV3InputForCanonical(t, test.canonical)
			if input.RootDefinitionDigest != input.SidecarDigest {
				t.Fatal("tampered canonical input did not receive matching recomputed digest witnesses")
			}
			if _, err := ValidateStoredV3(input); !errors.Is(err, ErrStoredUnavailable) {
				t.Fatalf("ValidateStoredV3() error = %v, want unavailable", err)
			}
		})
	}

	legacyDigest := frozenEncodingRevisionHashes["frozen-v3-advanced-balanced.json"]
	currentDigest := current.Digest
	for _, test := range []struct {
		name      string
		canonical []byte
		digest    string
	}{
		{name: "legacy canonical with current digest", canonical: legacyBytes, digest: currentDigest},
		{name: "current canonical with legacy digest", canonical: currentBytes, digest: legacyDigest},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := storedV3InputForCanonical(t, test.canonical)
			input.RootDefinitionDigest = test.digest
			input.SidecarDigest = test.digest
			if _, err := ValidateStoredV3(input); !errors.Is(err, ErrStoredUnavailable) {
				t.Fatalf("ValidateStoredV3() error = %v, want unavailable", err)
			}
		})
	}
}
