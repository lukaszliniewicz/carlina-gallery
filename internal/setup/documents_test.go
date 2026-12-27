package setup

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
)

func TestInstallationDocumentRoundTripAndCanonicalStability(t *testing.T) {
	sealed, err := SealInstallationDocument(testInstallationDocument())
	if err != nil {
		t.Fatalf("SealInstallationDocument() error = %v", err)
	}
	encoded, err := MarshalInstallationDocument(sealed)
	if err != nil {
		t.Fatalf("MarshalInstallationDocument() error = %v", err)
	}
	parsed, err := ParseInstallationDocument(encoded)
	if err != nil {
		t.Fatalf("ParseInstallationDocument() error = %v", err)
	}
	reencoded, err := MarshalInstallationDocument(parsed)
	if err != nil {
		t.Fatalf("MarshalInstallationDocument(parsed) error = %v", err)
	}
	if !bytes.Equal(encoded, reencoded) {
		t.Fatalf("canonical installation document changed:\nfirst=%s\nsecond=%s", encoded, reencoded)
	}
	if parsed.Digest != sealed.Digest {
		t.Fatalf("parsed digest = %q, want %q", parsed.Digest, sealed.Digest)
	}
}

func TestInstallationDocumentRejectsAdversarialEncodingAndUnsafeAuthority(t *testing.T) {
	sealed, err := SealInstallationDocument(testInstallationDocument())
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := MarshalInstallationDocument(sealed)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		encoded []byte
	}{
		{"unknown field", appendBeforeLastBrace(encoded, `,"extra":true`)},
		{"legacy web root prohibited", appendBeforeLastBrace(encoded, `,"web_root":"/opt/carlina/web"`)},
		{"current release revision prohibited", appendBeforeLastBrace(encoded, `,"current_release_revision":"`+strings.Repeat("a", 40)+`"`)},
		{"active Nextcloud endpoint prohibited", appendBeforeLastBrace(encoded, `,"active_nextcloud_endpoint":"https://cloud.example.test"`)},
		{"trailing value", append(append([]byte(nil), encoded...), []byte(` {}`)...)},
		{"duplicate field", bytes.Replace(encoded, []byte(`"version":`+strconv.Itoa(InstallationDocumentVersion)), []byte(`"version":`+strconv.Itoa(InstallationDocumentVersion)+`,"version":`+strconv.Itoa(InstallationDocumentVersion)), 1)},
		{"mutated digest", bytes.Replace(encoded, []byte(sealed.Digest[:8]), []byte("00000000"), 1)},
		{"noncanonical whitespace", append([]byte(" "), encoded...)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := ParseInstallationDocument(test.encoded); !errors.Is(err, ErrInvalidInstallationDocument) {
				t.Fatalf("ParseInstallationDocument() error = %v, want ErrInvalidInstallationDocument", err)
			}
		})
	}

	invalid := []struct {
		name   string
		mutate func(*InstallationDocument)
	}{
		{"unsupported profile", func(value *InstallationDocument) { value.Profile = "debian" }},
		{"wrong service identity", func(value *InstallationDocument) { value.ServiceUser = "root" }},
		{"wrong database identity", func(value *InstallationDocument) { value.PostgreSQLDatabase = "other" }},
		{"missing map profile", func(value *InstallationDocument) { value.MapProfile = "" }},
		{"unsupported map profile", func(value *InstallationDocument) { value.MapProfile = "external" }},
		{"noncanonical origin", func(value *InstallationDocument) { value.PublicOrigin = "https://gallery.example.test/" }},
		{"nonloopback HTTP", func(value *InstallationDocument) { value.ListenOrigin = "http://gallery.example.test" }},
		{"leading-zero default HTTPS port", func(value *InstallationDocument) { value.PublicOrigin = "https://gallery.example.test:0443" }},
		{"leading-zero non-default HTTPS port", func(value *InstallationDocument) { value.PublicOrigin = "https://gallery.example.test:0844" }},
		{"duplicate allowed origin", func(value *InstallationDocument) {
			value.AllowedNextcloudOrigins = []string{"https://cloud.example.test", "https://cloud.example.test"}
		}},
		{"unsorted allowed origins", func(value *InstallationDocument) {
			value.AllowedNextcloudOrigins = []string{"https://z.example.test", "https://a.example.test"}
		}},
		{"root path", func(value *InstallationDocument) { value.ReleaseRoot = "/" }},
		{"current release link overlaps release root", func(value *InstallationDocument) { value.CurrentReleaseLink = "/opt/carlina/releases/current" }},
		{"managed data overlap", func(value *InstallationDocument) { value.UnitDirectory = "/srv/carlina/data/units" }},
		{"file data overlap", func(value *InstallationDocument) { value.EnvironmentFile = "/srv/carlina/data/environment" }},
		{"release state must be exact recovery child", func(value *InstallationDocument) {
			value.ReleaseStateFile = "/var/lib/carlina-gallery/setup/other-state.json"
		}},
		{"other recovery child overlaps", func(value *InstallationDocument) {
			value.EnvironmentFile = "/var/lib/carlina-gallery/setup/environment"
		}},
	}
	for _, test := range invalid {
		t.Run(test.name, func(t *testing.T) {
			value := testInstallationDocument()
			test.mutate(&value)
			if _, err := SealInstallationDocument(value); !errors.Is(err, ErrInvalidInstallationDocument) {
				t.Fatalf("SealInstallationDocument() error = %v, want ErrInvalidInstallationDocument", err)
			}
		})
	}
}

func TestInstallationDocumentSealsCanonicalOpenVectorAuthority(t *testing.T) {
	bounds := [4]float64{14, 48, 25, 55}
	minimum, maximum := 3.0, 18.0
	profile := &config.OpenVectorMapConfig{
		StylePath: "/maps/open/style.json", Attribution: "Open data contributors", AttributionURL: "https://example.test/credits",
		Center: [2]float64{19.5, 50.1}, InitialZoom: 6.5, Bounds: &bounds, MinZoom: &minimum, MaxZoom: &maximum,
	}
	document := testInstallationDocument()
	document.MapProfile, document.MapOpenVector = "open-vector", profile
	sealed, err := SealInstallationDocument(document)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := MarshalInstallationDocument(sealed)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(encoded, []byte(`"map_open_vector":{"style_path":"/maps/open/style.json"`)) ||
		bytes.Contains(encoded, []byte(`"StylePath"`)) {
		t.Fatalf("open-vector wire grammar = %s", encoded)
	}
	parsed, err := ParseInstallationDocument(encoded)
	if err != nil || parsed.MapProfile != "open-vector" || parsed.MapOpenVector == nil ||
		parsed.MapOpenVector.StylePath != profile.StylePath || parsed.MapOpenVector.Bounds == nil {
		t.Fatalf("ParseInstallationDocument(open-vector) = %#v, %v", parsed.MapOpenVector, err)
	}

	profile.StylePath = "/mutated/style.json"
	profile.Bounds[0] = 0
	if sealed.MapOpenVector.StylePath != "/maps/open/style.json" || sealed.MapOpenVector.Bounds[0] != 14 {
		t.Fatalf("sealed document aliases caller map profile: %#v", sealed.MapOpenVector)
	}
	if _, err := MarshalInstallationDocument(sealed); err != nil {
		t.Fatalf("caller mutation changed sealed document: %v", err)
	}

	for _, adversarial := range [][]byte{
		bytes.Replace(encoded, []byte(`"map_open_vector":{`), []byte(`"map_open_vector":{"extra":true,`), 1),
		bytes.Replace(encoded, []byte(`"style_path":"/maps/open/style.json"`), []byte(`"style_path":"/maps/open/style.json","style_path":"/maps/open/style.json"`), 1),
	} {
		if _, err := ParseInstallationDocument(adversarial); !errors.Is(err, ErrInvalidInstallationDocument) {
			t.Fatalf("ParseInstallationDocument(adversarial map) error = %v", err)
		}
	}
}

func TestReleaseStateRoundTripAndGenerationFence(t *testing.T) {
	empty, err := SealReleaseState(ReleaseState{Version: ReleaseStateVersion})
	if err != nil {
		t.Fatalf("SealReleaseState(empty) error = %v", err)
	}
	emptyJSON, err := MarshalReleaseState(empty)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseReleaseState(emptyJSON); err != nil {
		t.Fatalf("ParseReleaseState(empty) error = %v", err)
	}

	state, err := SealReleaseState(testReleaseState())
	if err != nil {
		t.Fatalf("SealReleaseState() error = %v", err)
	}
	encoded, err := MarshalReleaseState(state)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseReleaseState(encoded)
	if err != nil {
		t.Fatalf("ParseReleaseState() error = %v", err)
	}
	reencoded, err := MarshalReleaseState(parsed)
	if err != nil || !bytes.Equal(encoded, reencoded) {
		t.Fatalf("release state canonical stability = %v, equal=%v", err, bytes.Equal(encoded, reencoded))
	}

	zeroGenerationCurrent := testReleaseRecord("a", 1)
	invalid := []struct {
		name  string
		state ReleaseState
	}{
		{"generation zero is empty only", ReleaseState{Version: ReleaseStateVersion, Current: &zeroGenerationCurrent}},
		{"missing current", ReleaseState{Version: ReleaseStateVersion, Generation: 1}},
		{"previous after current", releaseStateWithPreviousAfterCurrent()},
		{"candidate aliases current", releaseStateWithAliasedCandidate()},
		{"candidate phase closed", releaseStateWithInvalidCandidatePhase()},
		{"operation ID is UUID", releaseStateWithInvalidOperationID()},
		{"nil operation UUID", releaseStateWithOperationID("00000000-0000-0000-0000-000000000000")},
		{"invalid operation UUID variant", releaseStateWithOperationID("44444444-4444-4444-7444-444444444444")},
	}
	for _, test := range invalid {
		t.Run(test.name, func(t *testing.T) {
			if _, err := SealReleaseState(test.state); !errors.Is(err, ErrInvalidReleaseState) {
				t.Fatalf("SealReleaseState() error = %v, want ErrInvalidReleaseState", err)
			}
		})
	}
	if _, err := ParseReleaseState(append(append([]byte(nil), encoded...), []byte(` {}`)...)); !errors.Is(err, ErrInvalidReleaseState) {
		t.Fatalf("ParseReleaseState(trailing) error = %v, want ErrInvalidReleaseState", err)
	}
	restoreState := testReleaseState()
	restoreState.Candidate.Purpose = CandidatePurposeRestore
	restoreState = mustSealReleaseState(t, restoreState)
	restoreEncoded, err := MarshalReleaseState(restoreState)
	if err != nil {
		t.Fatal(err)
	}
	parsedRestore, err := ParseReleaseState(restoreEncoded)
	if err != nil || parsedRestore.Candidate == nil || parsedRestore.Candidate.Purpose != CandidatePurposeRestore {
		t.Fatalf("ParseReleaseState(restore purpose) = %#v, %v", parsedRestore.Candidate, err)
	}
	invalidPurpose := testReleaseState()
	invalidPurpose.Candidate.Purpose = "other"
	if _, err := SealReleaseState(invalidPurpose); !errors.Is(err, ErrInvalidReleaseState) {
		t.Fatalf("SealReleaseState(invalid purpose) error = %v, want ErrInvalidReleaseState", err)
	}
}

func TestReleaseStateSuccessorProtocol(t *testing.T) {
	empty := mustSealReleaseState(t, ReleaseState{Version: ReleaseStateVersion})
	prepared := mustSealReleaseState(t, ReleaseState{
		Version: ReleaseStateVersion, Generation: 1,
		Candidate: testCandidate("a", time.Date(2026, time.August, 11, 10, 0, 0, 0, time.UTC), "33333333-3333-4333-8333-333333333333", CandidatePhasePrepared),
	})
	requireReleaseSuccessor(t, empty, prepared)

	switched := advanceCandidateState(t, prepared, CandidatePhaseSwitched)
	requireReleaseSuccessor(t, prepared, switched)
	ready := advanceCandidateState(t, switched, CandidatePhaseReady)
	requireReleaseSuccessor(t, switched, ready)
	first := acceptCandidateState(t, ready, ready.Candidate.PreparedAt.Add(time.Minute))
	requireReleaseSuccessor(t, ready, first)
	if first.Previous != nil || first.Current == nil {
		t.Fatalf("first acceptance previous/current = %#v/%#v, want nil/non-nil", first.Previous, first.Current)
	}

	nextCandidate := testCandidate("b", first.Current.AcceptedAt.Add(time.Minute), "44444444-4444-4444-8444-444444444444", CandidatePhasePrepared)
	updatePrepared := mustSealReleaseState(t, ReleaseState{
		Version: ReleaseStateVersion, Generation: first.Generation + 1,
		Current: cloneReleaseRecord(first.Current), Previous: cloneReleaseRecord(first.Previous), Candidate: nextCandidate,
	})
	requireReleaseSuccessor(t, first, updatePrepared)
	updateSwitched := advanceCandidateState(t, updatePrepared, CandidatePhaseSwitched)
	updateForward := advanceCandidateState(t, updateSwitched, CandidatePhaseForward)
	updateReady := advanceCandidateState(t, updateForward, CandidatePhaseReady)
	requireReleaseSuccessor(t, updatePrepared, updateSwitched)
	requireReleaseSuccessor(t, updateSwitched, updateForward)
	requireReleaseSuccessor(t, updateForward, updateReady)
	updated := acceptCandidateState(t, updateReady, updateReady.Candidate.PreparedAt.Add(time.Minute))
	requireReleaseSuccessor(t, updateReady, updated)
	if !releaseRecordEqual(updated.Previous, first.Current) {
		t.Fatal("normal acceptance did not retain the old current release")
	}

	// Reusing the previous artifact is a rollback, but it records a new setup
	// operation so it cannot alias the historical acceptance record.
	rollbackCandidate := &CandidateRelease{
		Revision: updated.Previous.Revision, ManifestSHA256: updated.Previous.ManifestSHA256,
		SchemaMin: updated.Previous.SchemaMin, SchemaMax: updated.Previous.SchemaMax,
		PreparedAt: updated.Current.AcceptedAt.Add(time.Minute), OperationID: "55555555-5555-4555-8555-555555555555", Phase: CandidatePhasePrepared,
	}
	rollbackPrepared := mustSealReleaseState(t, ReleaseState{
		Version: ReleaseStateVersion, Generation: updated.Generation + 1,
		Current: cloneReleaseRecord(updated.Current), Previous: cloneReleaseRecord(updated.Previous), Candidate: rollbackCandidate,
	})
	requireReleaseSuccessor(t, updated, rollbackPrepared)
	rollbackSwitched := advanceCandidateState(t, rollbackPrepared, CandidatePhaseSwitched)
	rollbackReady := advanceCandidateState(t, rollbackSwitched, CandidatePhaseReady)
	rolledBack := acceptCandidateState(t, rollbackReady, rollbackReady.Candidate.PreparedAt.Add(time.Minute))
	requireReleaseSuccessor(t, rollbackPrepared, rollbackSwitched)
	requireReleaseSuccessor(t, rollbackSwitched, rollbackReady)
	requireReleaseSuccessor(t, rollbackReady, rolledBack)
	if rolledBack.Current.Revision != updated.Previous.Revision || !releaseRecordEqual(rolledBack.Previous, updated.Current) {
		t.Fatal("rollback acceptance did not rotate current and previous records")
	}

	t.Run("phase jump rejects", func(t *testing.T) {
		jump := advanceCandidateState(t, prepared, CandidatePhaseReady)
		requireInvalidReleaseSuccessor(t, prepared, jump)
		forwardJump := advanceCandidateState(t, prepared, CandidatePhaseForward)
		requireInvalidReleaseSuccessor(t, prepared, forwardJump)
		readyJump := advanceCandidateState(t, updateSwitched, CandidatePhaseReady)
		requireReleaseSuccessor(t, updateSwitched, readyJump) // no forward migration remains valid
		invalidForward := advanceCandidateState(t, updateForward, CandidatePhaseSwitched)
		requireInvalidReleaseSuccessor(t, updateForward, invalidForward)
	})
	t.Run("acceptance requires ready candidate", func(t *testing.T) {
		notReady := acceptCandidateState(t, switched, switched.Candidate.PreparedAt.Add(time.Minute))
		requireInvalidReleaseSuccessor(t, switched, notReady)
	})
	t.Run("generation jump rejects", func(t *testing.T) {
		jump := mustSealReleaseState(t, ReleaseState{
			Version: ReleaseStateVersion, Generation: prepared.Generation + 2,
			Candidate: cloneCandidateRelease(prepared.Candidate),
		})
		requireInvalidReleaseSuccessor(t, prepared, jump)
	})
	t.Run("generation regression rejects", func(t *testing.T) {
		requireInvalidReleaseSuccessor(t, prepared, empty)
	})
	t.Run("prepared abort preserves accepted state", func(t *testing.T) {
		aborted := mustSealReleaseState(t, ReleaseState{
			Version: ReleaseStateVersion, Generation: updatePrepared.Generation + 1,
			Current: cloneReleaseRecord(updatePrepared.Current), Previous: cloneReleaseRecord(updatePrepared.Previous),
		})
		requireReleaseSuccessor(t, updatePrepared, aborted)
	})
	t.Run("switched or ready abort rejects", func(t *testing.T) {
		for _, previous := range []ReleaseState{updateSwitched, updateReady} {
			aborted := mustSealReleaseState(t, ReleaseState{
				Version: ReleaseStateVersion, Generation: previous.Generation + 1,
				Current: cloneReleaseRecord(previous.Current), Previous: cloneReleaseRecord(previous.Previous),
			})
			requireInvalidReleaseSuccessor(t, previous, aborted)
		}
	})
	t.Run("initial abort cannot create nonzero empty state in any phase", func(t *testing.T) {
		for _, previous := range []ReleaseState{prepared, switched, ready} {
			next := ReleaseState{Version: ReleaseStateVersion, Generation: previous.Generation + 1}
			if _, err := SealReleaseState(next); !errors.Is(err, ErrInvalidReleaseState) {
				t.Fatalf("SealReleaseState(initial abort after %s) error = %v, want ErrInvalidReleaseState", previous.Candidate.Phase, err)
			}
			requireInvalidReleaseSuccessor(t, previous, next)
		}
	})
	t.Run("direct current previous swap rejects", func(t *testing.T) {
		swappedCurrent := cloneReleaseRecord(updated.Previous)
		swappedCurrent.AcceptedAt = updated.Current.AcceptedAt.Add(time.Minute)
		swapped := mustSealReleaseState(t, ReleaseState{
			Version: ReleaseStateVersion, Generation: updated.Generation + 1,
			Current: swappedCurrent, Previous: cloneReleaseRecord(updated.Current),
		})
		requireInvalidReleaseSuccessor(t, updated, swapped)
	})
}

func TestReleaseStateRecoverySuccessorProtocol(t *testing.T) {
	prepared := mustSealReleaseState(t, testReleaseState())
	switched := advanceCandidateState(t, prepared, CandidatePhaseSwitched)
	ready := advanceCandidateState(t, switched, CandidatePhaseReady)
	currentWithPrevious := testReleaseRecord("b", 4)
	previousRecord := testReleaseRecord("a", 2)
	switchedWithPrevious := mustSealReleaseState(t, ReleaseState{
		Version: ReleaseStateVersion, Generation: 3,
		Current: &currentWithPrevious, Previous: &previousRecord,
		Candidate: testCandidate("c", currentWithPrevious.AcceptedAt.Add(time.Minute), "88888888-8888-4888-8888-888888888888", CandidatePhaseSwitched),
	})

	for _, previous := range []ReleaseState{switched, ready, switchedWithPrevious} {
		next := mustSealReleaseState(t, ReleaseState{
			Version: ReleaseStateVersion, Generation: previous.Generation + 1,
			Current: cloneReleaseRecord(previous.Current), Previous: cloneReleaseRecord(previous.Previous),
		})
		if err := ValidateReleaseStateRecoverySuccessor(previous, next); err != nil {
			t.Fatalf("ValidateReleaseStateRecoverySuccessor(%s) error = %v", previous.Candidate.Phase, err)
		}
		requireInvalidReleaseSuccessor(t, previous, next)
	}

	tests := []struct {
		name     string
		previous ReleaseState
		next     func(ReleaseState) ReleaseState
	}{
		{
			name: "prepared candidate", previous: prepared,
			next: exactRecoveryState,
		},
		{
			name: "first install has no current", previous: mustSealReleaseState(t, ReleaseState{
				Version: ReleaseStateVersion, Generation: 1,
				Candidate: testCandidate("c", time.Date(2026, time.August, 11, 11, 0, 0, 0, time.UTC), "66666666-6666-4666-8666-666666666666", CandidatePhaseSwitched),
			}),
			next: exactRecoveryState,
		},
		{
			name: "changed current", previous: switched,
			next: func(previous ReleaseState) ReleaseState {
				next := exactRecoveryState(previous)
				next.Current.AcceptedAt = next.Current.AcceptedAt.Add(time.Minute)
				return mustSealReleaseState(t, next)
			},
		},
		{
			name: "changed previous", previous: switchedWithPrevious,
			next: func(previous ReleaseState) ReleaseState {
				next := exactRecoveryState(previous)
				next.Previous.SchemaMax++
				return mustSealReleaseState(t, next)
			},
		},
		{
			name: "retained candidate", previous: switched,
			next: func(previous ReleaseState) ReleaseState {
				next := exactRecoveryState(previous)
				next.Candidate = cloneCandidateRelease(previous.Candidate)
				return mustSealReleaseState(t, next)
			},
		},
		{
			name: "replaced candidate", previous: switched,
			next: func(previous ReleaseState) ReleaseState {
				next := exactRecoveryState(previous)
				next.Candidate = testCandidate("d", previous.Current.AcceptedAt.Add(time.Minute), "77777777-7777-4777-8777-777777777777", CandidatePhasePrepared)
				return mustSealReleaseState(t, next)
			},
		},
		{
			name: "nonadjacent generation", previous: switched,
			next: func(previous ReleaseState) ReleaseState {
				next := exactRecoveryState(previous)
				next.Generation++
				return mustSealReleaseState(t, next)
			},
		},
		{
			name: "unsealed next", previous: switched,
			next: func(previous ReleaseState) ReleaseState {
				next := exactRecoveryState(previous)
				next.Digest = strings.Repeat("0", 64)
				return next
			},
		},
		{
			name: "unsealed previous", previous: func() ReleaseState {
				unsealed := switched
				unsealed.Digest = strings.Repeat("0", 64)
				return unsealed
			}(),
			next: func(_ ReleaseState) ReleaseState { return exactRecoveryState(switched) },
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := ValidateReleaseStateRecoverySuccessor(test.previous, test.next(test.previous)); !errors.Is(err, ErrInvalidReleaseStateSuccessor) {
				t.Fatalf("ValidateReleaseStateRecoverySuccessor() error = %v, want ErrInvalidReleaseStateSuccessor", err)
			}
		})
	}
}

func exactRecoveryState(previous ReleaseState) ReleaseState {
	return ReleaseState{
		Version: ReleaseStateVersion, Generation: previous.Generation + 1,
		Current: cloneReleaseRecord(previous.Current), Previous: cloneReleaseRecord(previous.Previous),
	}
}

func TestLocalRootManifestRoundTripOrderingAndOverlap(t *testing.T) {
	emptyInitial, err := SealLocalRootManifestDocument(LocalRootManifestDocument{
		Version: LocalRootManifestDocumentVersion, Generation: 0, Roots: []LocalRootEntry{},
	})
	if err != nil {
		t.Fatalf("SealLocalRootManifestDocument(empty initial) error = %v", err)
	}
	emptyInitialJSON, err := MarshalLocalRootManifestDocument(emptyInitial)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseLocalRootManifestDocument(emptyInitialJSON); err != nil {
		t.Fatalf("ParseLocalRootManifestDocument(empty initial) error = %v", err)
	}
	if _, err := SealLocalRootManifestDocument(LocalRootManifestDocument{
		Version: LocalRootManifestDocumentVersion, Generation: 3, Roots: []LocalRootEntry{},
	}); err != nil {
		t.Fatalf("SealLocalRootManifestDocument(deliberate clear) error = %v", err)
	}

	document, err := SealLocalRootManifestDocument(testLocalRootManifest())
	if err != nil {
		t.Fatalf("SealLocalRootManifestDocument() error = %v", err)
	}
	encoded, err := MarshalLocalRootManifestDocument(document)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseLocalRootManifestDocument(encoded)
	if err != nil {
		t.Fatalf("ParseLocalRootManifestDocument() error = %v", err)
	}
	reencoded, err := MarshalLocalRootManifestDocument(parsed)
	if err != nil || !bytes.Equal(encoded, reencoded) {
		t.Fatalf("local root canonical stability = %v, equal=%v", err, bytes.Equal(encoded, reencoded))
	}

	invalid := []struct {
		name   string
		mutate func(*LocalRootManifestDocument)
	}{
		{"out of order", func(value *LocalRootManifestDocument) {
			value.Roots[0], value.Roots[1] = value.Roots[1], value.Roots[0]
		}},
		{"duplicate ID", func(value *LocalRootManifestDocument) { value.Roots[1].ID = value.Roots[0].ID }},
		{"lexical overlap", func(value *LocalRootManifestDocument) { value.Roots[1].HostPath = "/photos/one/child" }},
		{"nonclean path", func(value *LocalRootManifestDocument) { value.Roots[0].HostPath = "/photos/one/../one" }},
		{"generation zero has no roots", func(value *LocalRootManifestDocument) { value.Generation = 0 }},
	}
	for _, test := range invalid {
		t.Run(test.name, func(t *testing.T) {
			value := testLocalRootManifest()
			test.mutate(&value)
			if _, err := SealLocalRootManifestDocument(value); !errors.Is(err, ErrInvalidLocalRootManifest) {
				t.Fatalf("SealLocalRootManifestDocument() error = %v, want ErrInvalidLocalRootManifest", err)
			}
		})
	}
	if _, err := ParseLocalRootManifestDocument(appendBeforeLastBrace(encoded, `,"extra":1`)); !errors.Is(err, ErrInvalidLocalRootManifest) {
		t.Fatalf("ParseLocalRootManifestDocument(unknown) error = %v, want ErrInvalidLocalRootManifest", err)
	}
}

func TestLocalRootManifestSuccessor(t *testing.T) {
	empty := mustSealLocalRootManifest(t, LocalRootManifestDocument{
		Version: LocalRootManifestDocumentVersion, Generation: 0, Roots: []LocalRootEntry{},
	})
	added := mustSealLocalRootManifest(t, LocalRootManifestDocument{
		Version: LocalRootManifestDocumentVersion, Generation: 1, Roots: []LocalRootEntry{{ID: "one", Label: "One", HostPath: "/photos/one"}},
	})
	if err := ValidateLocalRootManifestSuccessor(empty, added); err != nil {
		t.Fatalf("ValidateLocalRootManifestSuccessor(add) error = %v", err)
	}
	noOp := mustSealLocalRootManifest(t, LocalRootManifestDocument{
		Version: LocalRootManifestDocumentVersion, Generation: 2, Roots: append([]LocalRootEntry(nil), added.Roots...),
	})
	if err := ValidateLocalRootManifestSuccessor(added, noOp); !errors.Is(err, ErrInvalidLocalRootManifestSuccessor) {
		t.Fatalf("ValidateLocalRootManifestSuccessor(no-op) error = %v, want ErrInvalidLocalRootManifestSuccessor", err)
	}
	jump := mustSealLocalRootManifest(t, LocalRootManifestDocument{
		Version: LocalRootManifestDocumentVersion, Generation: 3, Roots: []LocalRootEntry{},
	})
	if err := ValidateLocalRootManifestSuccessor(added, jump); !errors.Is(err, ErrInvalidLocalRootManifestSuccessor) {
		t.Fatalf("ValidateLocalRootManifestSuccessor(jump) error = %v, want ErrInvalidLocalRootManifestSuccessor", err)
	}
}

func TestReleaseManifestSignatureAndUnsafeEntries(t *testing.T) {
	manifest, err := SealReleaseManifest(testReleaseManifest())
	if err != nil {
		t.Fatalf("SealReleaseManifest() error = %v", err)
	}
	encoded, err := MarshalReleaseManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseReleaseManifest(encoded)
	if err != nil {
		t.Fatalf("ParseReleaseManifest() error = %v", err)
	}
	reencoded, err := MarshalReleaseManifest(parsed)
	if err != nil || !bytes.Equal(encoded, reencoded) {
		t.Fatalf("release manifest canonical stability = %v, equal=%v", err, bytes.Equal(encoded, reencoded))
	}
	if _, err := ReleaseManifestDigest(parsed); err != nil {
		t.Fatalf("ReleaseManifestDigest() error = %v", err)
	}

	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signature := ed25519.Sign(private, encoded)
	if err := VerifyReleaseManifest(parsed, signature, "release-test", map[string]ed25519.PublicKey{"release-test": public}); err != nil {
		t.Fatalf("VerifyReleaseManifest() error = %v", err)
	}
	if err := VerifyReleaseManifest(parsed, signature, "release-test", map[string]ed25519.PublicKey{}); !errors.Is(err, ErrUnknownReleaseTrustKey) {
		t.Fatalf("VerifyReleaseManifest(unknown key) error = %v, want ErrUnknownReleaseTrustKey", err)
	}
	brokenSignature := append([]byte(nil), signature...)
	brokenSignature[0] ^= 1
	if err := VerifyReleaseManifest(parsed, brokenSignature, "release-test", map[string]ed25519.PublicKey{"release-test": public}); !errors.Is(err, ErrInvalidReleaseSignature) {
		t.Fatalf("VerifyReleaseManifest(bad signature) error = %v, want ErrInvalidReleaseSignature", err)
	}
	secondaryPublic, secondaryPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	secondary := parsed
	secondary.KeyID = "release-secondary"
	secondary, err = SealReleaseManifest(secondary)
	if err != nil {
		t.Fatal(err)
	}
	secondaryBytes, err := MarshalReleaseManifest(secondary)
	if err != nil {
		t.Fatal(err)
	}
	secondarySignature := ed25519.Sign(secondaryPrivate, secondaryBytes)
	if err := VerifyReleaseManifest(secondary, secondarySignature, "release-test", map[string]ed25519.PublicKey{"release-test": public, "release-secondary": secondaryPublic}); !errors.Is(err, ErrUnexpectedReleaseTrustKey) {
		t.Fatalf("VerifyReleaseManifest(non-pinned key) error = %v, want ErrUnexpectedReleaseTrustKey", err)
	}

	invalid := []struct {
		name   string
		mutate func(*ReleaseManifest)
	}{
		{"unsafe absolute path", func(value *ReleaseManifest) { value.Files[0].Path = "/bin/galleryd" }},
		{"unsafe parent path", func(value *ReleaseManifest) { value.Files[0].Path = "bin/../galleryd" }},
		{"unsafe special mode", func(value *ReleaseManifest) { value.Files[0].Mode = 0o666 }},
		{"reserved manifest sidecar", func(value *ReleaseManifest) { value.Files[0].Path = ReleaseManifestFilename }},
		{"reserved signature sidecar", func(value *ReleaseManifest) { value.Files[0].Path = ReleaseManifestSignatureFilename }},
		{"out of order path", func(value *ReleaseManifest) { value.Files[0], value.Files[1] = value.Files[1], value.Files[0] }},
		{"wrong tree digest", func(value *ReleaseManifest) { value.TreeSHA256 = strings.Repeat("0", 64) }},
	}
	for _, test := range invalid {
		t.Run(test.name, func(t *testing.T) {
			value := testReleaseManifest()
			sealed, sealErr := SealReleaseManifest(value)
			if sealErr != nil {
				t.Fatalf("baseline seal error = %v", sealErr)
			}
			test.mutate(&sealed)
			if _, err := MarshalReleaseManifest(sealed); !errors.Is(err, ErrInvalidReleaseManifest) {
				t.Fatalf("MarshalReleaseManifest() error = %v, want ErrInvalidReleaseManifest", err)
			}
		})
	}
	if _, err := ParseReleaseManifest(appendBeforeLastBrace(encoded, `,"extra":true`)); !errors.Is(err, ErrInvalidReleaseManifest) {
		t.Fatalf("ParseReleaseManifest(unknown) error = %v, want ErrInvalidReleaseManifest", err)
	}
}

func TestReleaseManifestV2RequiresExactRuntimeContractV5(t *testing.T) {
	manifest, err := SealReleaseManifest(testReleaseManifest())
	if err != nil {
		t.Fatal(err)
	}
	legacy := manifest
	legacy.Version = 1
	if _, err := SealReleaseManifest(legacy); !errors.Is(err, ErrInvalidReleaseManifest) {
		t.Fatalf("SealReleaseManifest(legacy) error = %v", err)
	}
	wrong := manifest
	wrong.RuntimeContract = "other"
	if _, err := SealReleaseManifest(wrong); !errors.Is(err, ErrInvalidReleaseManifest) {
		t.Fatalf("SealReleaseManifest(wrong runtime contract) error = %v", err)
	}
	legacyRuntime := manifest
	legacyRuntime.RuntimeContract = ReleaseRuntimeContractV1
	if _, err := SealReleaseManifest(legacyRuntime); !errors.Is(err, ErrInvalidReleaseManifest) {
		t.Fatalf("SealReleaseManifest(legacy runtime contract) error = %v", err)
	}
	legacyRuntime.RuntimeContract = ReleaseRuntimeContractV2
	if _, err := SealReleaseManifest(legacyRuntime); !errors.Is(err, ErrInvalidReleaseManifest) {
		t.Fatalf("SealReleaseManifest(v2 runtime contract) error = %v", err)
	}
	legacyRuntime.RuntimeContract = ReleaseRuntimeContractV3
	if _, err := SealReleaseManifest(legacyRuntime); !errors.Is(err, ErrInvalidReleaseManifest) {
		t.Fatalf("SealReleaseManifest(v3 runtime contract) error = %v", err)
	}
	legacyRuntime.RuntimeContract = ReleaseRuntimeContractV4
	if _, err := SealReleaseManifest(legacyRuntime); !errors.Is(err, ErrInvalidReleaseManifest) {
		t.Fatalf("previous preview runtime accepted: %v", err)
	}
	encoded, err := MarshalReleaseManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	withoutContract := bytes.Replace(encoded, []byte(`"runtime_contract":"`+ReleaseRuntimeContractV5+`",`), nil, 1)
	if _, err := ParseReleaseManifest(withoutContract); !errors.Is(err, ErrInvalidReleaseManifest) {
		t.Fatalf("ParseReleaseManifest(without runtime contract) error = %v", err)
	}
	legacyBytes := bytes.Replace(encoded, []byte(`"runtime_contract":"`+ReleaseRuntimeContractV5+`"`), []byte(`"runtime_contract":"`+ReleaseRuntimeContractV3+`"`), 1)
	if _, err := ParseReleaseManifest(legacyBytes); !errors.Is(err, ErrInvalidReleaseManifest) {
		t.Fatalf("ParseReleaseManifest(legacy runtime contract) error = %v", err)
	}
	for _, test := range []struct {
		name   string
		mutate func(*ReleaseManifest)
	}{
		{name: "missing galleryd", mutate: func(manifest *ReleaseManifest) { removeManifestFile(manifest, "galleryd") }},
		{name: "galleryd wrong mode", mutate: func(manifest *ReleaseManifest) { setManifestFileMode(manifest, "galleryd", 0o644) }},
		{name: "galleryd empty", mutate: func(manifest *ReleaseManifest) { setManifestFileLength(manifest, "galleryd", 0) }},
		{name: "web wrong mode", mutate: func(manifest *ReleaseManifest) { setManifestFileMode(manifest, "web/index.html", 0o755) }},
		{name: "web empty", mutate: func(manifest *ReleaseManifest) { setManifestFileLength(manifest, "web/index.html", 0) }},
		{name: "missing builder", mutate: func(manifest *ReleaseManifest) { removeManifestFile(manifest, "scripts/build-media-stack.sh") }},
		{name: "builder wrong mode", mutate: func(manifest *ReleaseManifest) { setManifestFileMode(manifest, "scripts/build-media-stack.sh", 0o644) }},
		{name: "builder empty", mutate: func(manifest *ReleaseManifest) { setManifestFileLength(manifest, "scripts/build-media-stack.sh", 0) }},
		{name: "missing vips wrapper", mutate: func(manifest *ReleaseManifest) { removeManifestFile(manifest, "scripts/carlina-vips") }},
		{name: "vips wrapper wrong mode", mutate: func(manifest *ReleaseManifest) { setManifestFileMode(manifest, "scripts/carlina-vips", 0o644) }},
		{name: "vips wrapper empty", mutate: func(manifest *ReleaseManifest) { setManifestFileLength(manifest, "scripts/carlina-vips", 0) }},
		{name: "missing vipsheader wrapper", mutate: func(manifest *ReleaseManifest) { removeManifestFile(manifest, "scripts/carlina-vipsheader") }},
		{name: "vipsheader wrapper wrong mode", mutate: func(manifest *ReleaseManifest) { setManifestFileMode(manifest, "scripts/carlina-vipsheader", 0o644) }},
		{name: "vipsheader wrapper empty", mutate: func(manifest *ReleaseManifest) { setManifestFileLength(manifest, "scripts/carlina-vipsheader", 0) }},
		{name: "missing libraw source", mutate: func(manifest *ReleaseManifest) { removeManifestFile(manifest, "scripts/libraw-capabilities.cpp") }},
		{name: "libraw source wrong mode", mutate: func(manifest *ReleaseManifest) {
			setManifestFileMode(manifest, "scripts/libraw-capabilities.cpp", 0o755)
		}},
		{name: "libraw source empty", mutate: func(manifest *ReleaseManifest) { setManifestFileLength(manifest, "scripts/libraw-capabilities.cpp", 0) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			candidate := testReleaseManifest()
			test.mutate(&candidate)
			if _, err := SealReleaseManifest(candidate); !errors.Is(err, ErrInvalidReleaseManifest) {
				t.Fatalf("SealReleaseManifest() error = %v", err)
			}
			// Recompute only the tree field so parsing reaches the v2 shape
			// contract rather than rejecting a stale digest first.
			tree, err := releaseTreeDigest(candidate.Files)
			if err != nil {
				t.Fatal(err)
			}
			candidate.TreeSHA256 = tree
			encoded, err := json.Marshal(candidate)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ParseReleaseManifest(encoded); !errors.Is(err, ErrInvalidReleaseManifest) {
				t.Fatalf("ParseReleaseManifest() error = %v", err)
			}
		})
	}
}

func testInstallationDocument() InstallationDocument {
	return InstallationDocument{
		Version: InstallationDocumentVersion, Profile: ProfileUbuntu2404,
		MapProfile:  mapProfileDisabled,
		ServiceUser: "nc-gallery", ServiceGroup: "nc-gallery",
		PostgreSQLCluster: "16/main", PostgreSQLRole: "nc-gallery", PostgreSQLDatabase: "carlina_gallery",
		ReleaseRoot: "/opt/carlina/releases", ReleaseTrustKeyID: "release-test", ReleaseStateFile: "/var/lib/carlina-gallery/setup/release-state.json",
		DataRoot: "/srv/carlina/data", ManagedOriginalsRoot: "/srv/carlina/data/managed-originals",
		DerivativesRoot: "/srv/carlina/data/derivatives", StagingRoot: "/srv/carlina/data/staging",
		QuarantineRoot: "/srv/carlina/data/quarantine", BackupRoot: "/srv/carlina/data/backups",
		PublicOrigin: "https://gallery.example.test", ListenOrigin: "http://127.0.0.1:8080",
		AllowedNextcloudOrigins: []string{"https://cloud.example.test", "https://cloud2.example.test"},
		LocalRootManifestFile:   "/etc/carlina/local-roots.json", ActiveKeyID: "active.key-1", ActiveKeyFile: "/etc/carlina/credential.key",
		PreviousKeyManifestFile: "/etc/carlina/previous-keys.json", EnvironmentFile: "/etc/carlina/environment",
		UnitDirectory: "/etc/systemd/system", CurrentReleaseLink: "/opt/carlina/current", MediaStackRoot: "/opt/carlina/media",
		RecoveryDirectory: "/var/lib/carlina-gallery/setup",
	}
}

func testReleaseState() ReleaseState {
	current := testReleaseRecord("a", 2)
	return ReleaseState{Version: ReleaseStateVersion, Generation: 2, Current: &current,
		Candidate: testCandidate("b", current.AcceptedAt.Add(time.Minute), "33333333-3333-4333-8333-333333333333", CandidatePhasePrepared)}
}

func testReleaseRecord(revisionLetter string, minute int) ReleaseRecord {
	return ReleaseRecord{
		Revision: strings.Repeat(revisionLetter, 40), ManifestSHA256: strings.Repeat(revisionLetter, 64), SchemaMin: 1, SchemaMax: 3,
		AcceptedAt: time.Date(2026, time.August, 11, 9, minute, 0, 0, time.UTC), OperationID: testOperationID(revisionLetter),
	}
}

func releaseStateWithPreviousAfterCurrent() ReleaseState {
	current := testReleaseRecord("b", 2)
	previous := testReleaseRecord("a", 3)
	return ReleaseState{Version: ReleaseStateVersion, Generation: 2, Current: &current, Previous: &previous}
}

func releaseStateWithAliasedCandidate() ReleaseState {
	current := testReleaseRecord("a", 2)
	candidate := testCandidate("b", current.AcceptedAt.Add(time.Minute), "33333333-3333-4333-8333-333333333333", CandidatePhasePrepared)
	candidate.Revision = current.Revision
	return ReleaseState{Version: ReleaseStateVersion, Generation: 2, Current: &current, Candidate: candidate}
}

func releaseStateWithInvalidCandidatePhase() ReleaseState {
	state := testReleaseState()
	state.Candidate.Phase = "unbounded"
	return state
}

func releaseStateWithInvalidOperationID() ReleaseState {
	state := testReleaseState()
	state.Current.OperationID = "not-a-uuid"
	return state
}

func releaseStateWithOperationID(operationID string) ReleaseState {
	state := testReleaseState()
	state.Current.OperationID = operationID
	return state
}

func testOperationID(revisionLetter string) string {
	switch revisionLetter {
	case "a":
		return "11111111-1111-4111-8111-111111111111"
	case "b":
		return "22222222-2222-4222-8222-222222222222"
	default:
		return "44444444-4444-4444-8444-444444444444"
	}
}

func testCandidate(revisionLetter string, preparedAt time.Time, operationID string, phase CandidatePhase) *CandidateRelease {
	return &CandidateRelease{
		Revision: strings.Repeat(revisionLetter, 40), ManifestSHA256: strings.Repeat(revisionLetter, 64), SchemaMin: 1, SchemaMax: 3,
		PreparedAt: preparedAt, OperationID: operationID, Phase: phase,
	}
}

func mustSealReleaseState(t *testing.T, state ReleaseState) ReleaseState {
	t.Helper()
	sealed, err := SealReleaseState(state)
	if err != nil {
		t.Fatalf("SealReleaseState() error = %v", err)
	}
	return sealed
}

func advanceCandidateState(t *testing.T, previous ReleaseState, phase CandidatePhase) ReleaseState {
	t.Helper()
	next := ReleaseState{
		Version: ReleaseStateVersion, Generation: previous.Generation + 1,
		Current: cloneReleaseRecord(previous.Current), Previous: cloneReleaseRecord(previous.Previous), Candidate: cloneCandidateRelease(previous.Candidate),
	}
	next.Candidate.Phase = phase
	return mustSealReleaseState(t, next)
}

func acceptCandidateState(t *testing.T, previous ReleaseState, acceptedAt time.Time) ReleaseState {
	t.Helper()
	candidate := previous.Candidate
	current := &ReleaseRecord{
		Revision: candidate.Revision, ManifestSHA256: candidate.ManifestSHA256, SchemaMin: candidate.SchemaMin, SchemaMax: candidate.SchemaMax,
		AcceptedAt: acceptedAt, OperationID: candidate.OperationID,
	}
	return mustSealReleaseState(t, ReleaseState{
		Version: ReleaseStateVersion, Generation: previous.Generation + 1,
		Current: current, Previous: cloneReleaseRecord(previous.Current),
	})
}

func requireReleaseSuccessor(t *testing.T, previous, next ReleaseState) {
	t.Helper()
	if err := ValidateReleaseStateSuccessor(previous, next); err != nil {
		t.Fatalf("ValidateReleaseStateSuccessor() error = %v", err)
	}
}

func requireInvalidReleaseSuccessor(t *testing.T, previous, next ReleaseState) {
	t.Helper()
	if err := ValidateReleaseStateSuccessor(previous, next); !errors.Is(err, ErrInvalidReleaseStateSuccessor) {
		t.Fatalf("ValidateReleaseStateSuccessor() error = %v, want ErrInvalidReleaseStateSuccessor", err)
	}
}

func mustSealLocalRootManifest(t *testing.T, document LocalRootManifestDocument) LocalRootManifestDocument {
	t.Helper()
	sealed, err := SealLocalRootManifestDocument(document)
	if err != nil {
		t.Fatalf("SealLocalRootManifestDocument() error = %v", err)
	}
	return sealed
}

func testLocalRootManifest() LocalRootManifestDocument {
	return LocalRootManifestDocument{
		Version: LocalRootManifestDocumentVersion, Generation: 7,
		Roots: []LocalRootEntry{{ID: "one", Label: "One", HostPath: "/photos/one"}, {ID: "two", Label: "Two", HostPath: "/photos/two"}},
	}
}

func testReleaseManifest() ReleaseManifest {
	return ReleaseManifest{
		Version: ReleaseManifestVersion, KeyID: "release-test", Revision: strings.Repeat("a", 40), SchemaMin: 1, SchemaMax: 3,
		MediaStackIdentity: "libvips-8.16.0-libraw-0.21", RuntimeContract: ReleaseRuntimeContractV5,
		Files: []ReleaseFileEntry{
			{Path: "galleryd", Mode: 0o755, Length: 123, SHA256: strings.Repeat("a", 64)},
			{Path: "scripts/build-media-stack.sh", Mode: 0o755, Length: 123, SHA256: strings.Repeat("b", 64)},
			{Path: "scripts/carlina-vips", Mode: 0o755, Length: 123, SHA256: strings.Repeat("c", 64)},
			{Path: "scripts/carlina-vipsheader", Mode: 0o755, Length: 123, SHA256: strings.Repeat("d", 64)},
			{Path: "scripts/libraw-capabilities.cpp", Mode: 0o644, Length: 123, SHA256: strings.Repeat("e", 64)},
			{Path: "web/index.html", Mode: 0o644, Length: 456, SHA256: strings.Repeat("f", 64)},
		},
	}
}

func removeManifestFile(manifest *ReleaseManifest, path string) {
	for index, entry := range manifest.Files {
		if entry.Path == path {
			manifest.Files = append(manifest.Files[:index], manifest.Files[index+1:]...)
			return
		}
	}
}

func setManifestFileMode(manifest *ReleaseManifest, path string, mode uint32) {
	for index := range manifest.Files {
		if manifest.Files[index].Path == path {
			manifest.Files[index].Mode = mode
			return
		}
	}
}

func setManifestFileLength(manifest *ReleaseManifest, path string, length int64) {
	for index := range manifest.Files {
		if manifest.Files[index].Path == path {
			manifest.Files[index].Length = length
			return
		}
	}
}

func appendBeforeLastBrace(document []byte, suffix string) []byte {
	result := append([]byte(nil), document...)
	return append(append(result[:len(result)-1], []byte(suffix)...), '}')
}
