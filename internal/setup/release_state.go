package setup

import (
	"bytes"
	"encoding/json"
	"time"
)

const releaseStateDigestDomain = "carlina.gallery.setup.release-state.v1\x00"

// CandidatePhase is the durable, closed progress marker for a single release
// activation. It is not a generic workflow engine state.
type CandidatePhase string

const (
	CandidatePhasePrepared CandidatePhase = "prepared"
	CandidatePhaseSwitched CandidatePhase = "switched"
	// CandidatePhaseForward records that the candidate's database has crossed
	// the accepted predecessor's compatibility ceiling.  From this point the
	// predecessor must never be reactivated: recovery can only resume this
	// exact sealed candidate.
	CandidatePhaseForward CandidatePhase = "forward"
	CandidatePhaseReady   CandidatePhase = "ready"
)

// CandidatePurpose distinguishes the one recovery protocol whose switched
// database/files cannot be rolled back by the ordinary release-recovery path.
// Empty is the normal install/update/rollback purpose and preserves the
// canonical encoding of all existing release states.
type CandidatePurpose string

const CandidatePurposeRestore CandidatePurpose = "restore"

// ReleaseRecord identifies one accepted immutable release. OperationID makes
// its acceptance attributable to the one setup command that recorded it.
type ReleaseRecord struct {
	Revision       string    `json:"revision"`
	ManifestSHA256 string    `json:"manifest_sha256"`
	SchemaMin      uint32    `json:"schema_min"`
	SchemaMax      uint32    `json:"schema_max"`
	AcceptedAt     time.Time `json:"accepted_at"`
	OperationID    string    `json:"operation_id"`
}

// CandidateRelease identifies a release that may be reconciled after a setup
// interruption. PreparedAt is deliberately distinct from accepted timestamps:
// a candidate is not current merely because it exists in this document.
type CandidateRelease struct {
	Revision       string           `json:"revision"`
	ManifestSHA256 string           `json:"manifest_sha256"`
	SchemaMin      uint32           `json:"schema_min"`
	SchemaMax      uint32           `json:"schema_max"`
	PreparedAt     time.Time        `json:"prepared_at"`
	OperationID    string           `json:"operation_id"`
	Purpose        CandidatePurpose `json:"purpose,omitempty"`
	Phase          CandidatePhase   `json:"phase"`
}

// ReleaseState is mutable root authority. Generation fencing and compare-and-
// swap writes are intentionally implemented by a later persistence adapter;
// this type only validates a single exact generation snapshot.
type ReleaseState struct {
	Version    int               `json:"version"`
	Digest     string            `json:"digest"`
	Generation uint64            `json:"generation"`
	Current    *ReleaseRecord    `json:"current"`
	Previous   *ReleaseRecord    `json:"previous"`
	Candidate  *CandidateRelease `json:"candidate"`
}

type unsignedReleaseState struct {
	Version    int               `json:"version"`
	Generation uint64            `json:"generation"`
	Current    *ReleaseRecord    `json:"current"`
	Previous   *ReleaseRecord    `json:"previous"`
	Candidate  *CandidateRelease `json:"candidate"`
}

func (state ReleaseState) unsigned() unsignedReleaseState {
	return unsignedReleaseState{
		Version: state.Version, Generation: state.Generation,
		Current: cloneReleaseRecord(state.Current), Previous: cloneReleaseRecord(state.Previous),
		Candidate: cloneCandidateRelease(state.Candidate),
	}
}

func cloneReleaseRecord(value *ReleaseRecord) *ReleaseRecord {
	if value == nil {
		return nil
	}
	result := *value
	return &result
}

func cloneCandidateRelease(value *CandidateRelease) *CandidateRelease {
	if value == nil {
		return nil
	}
	result := *value
	return &result
}

// SealReleaseState validates a candidate snapshot and attaches its
// domain-separated digest. It does not persist or advance its generation.
func SealReleaseState(state ReleaseState) (ReleaseState, error) {
	state.Digest = ""
	if !validReleaseState(state, false) {
		return ReleaseState{}, ErrInvalidReleaseState
	}
	digest, err := canonicalDigest(releaseStateDigestDomain, state.unsigned())
	if err != nil {
		return ReleaseState{}, ErrInvalidReleaseState
	}
	state.Digest = digest
	return state, nil
}

// MarshalReleaseState returns the sole persistent encoding of a complete,
// generation-fenced state snapshot.
func MarshalReleaseState(state ReleaseState) ([]byte, error) {
	if !validReleaseState(state, true) {
		return nil, ErrInvalidReleaseState
	}
	digest, err := canonicalDigest(releaseStateDigestDomain, state.unsigned())
	if err != nil || state.Digest != digest {
		return nil, ErrInvalidReleaseState
	}
	encoded, err := json.Marshal(state)
	if err != nil {
		return nil, ErrInvalidReleaseState
	}
	return encoded, nil
}

// ParseReleaseState accepts only an exact canonical generation snapshot.
func ParseReleaseState(encoded []byte) (ReleaseState, error) {
	fields, err := decodeJSONObject(encoded)
	if err != nil || !exactFields(fields, "version", "digest", "generation", "current", "previous", "candidate") {
		return ReleaseState{}, ErrInvalidReleaseState
	}
	var state ReleaseState
	if decodeValue(fields["version"], &state.Version) != nil ||
		decodeValue(fields["digest"], &state.Digest) != nil ||
		decodeValue(fields["generation"], &state.Generation) != nil {
		return ReleaseState{}, ErrInvalidReleaseState
	}
	var parsed bool
	if state.Current, parsed = decodeOptionalReleaseRecord(fields["current"]); !parsed {
		return ReleaseState{}, ErrInvalidReleaseState
	}
	if state.Previous, parsed = decodeOptionalReleaseRecord(fields["previous"]); !parsed {
		return ReleaseState{}, ErrInvalidReleaseState
	}
	if state.Candidate, parsed = decodeOptionalCandidateRelease(fields["candidate"]); !parsed || !validReleaseState(state, true) {
		return ReleaseState{}, ErrInvalidReleaseState
	}
	canonical, err := MarshalReleaseState(state)
	if err != nil || !bytes.Equal(encoded, canonical) {
		return ReleaseState{}, ErrInvalidReleaseState
	}
	return state, nil
}

func decodeOptionalReleaseRecord(raw json.RawMessage) (*ReleaseRecord, bool) {
	if bytes.Equal(raw, []byte("null")) {
		return nil, true
	}
	fields, err := decodeJSONObject(raw)
	if err != nil || !exactFields(fields, "revision", "manifest_sha256", "schema_min", "schema_max", "accepted_at", "operation_id") {
		return nil, false
	}
	value := &ReleaseRecord{}
	if decodeValue(fields["revision"], &value.Revision) != nil ||
		decodeValue(fields["manifest_sha256"], &value.ManifestSHA256) != nil ||
		decodeValue(fields["schema_min"], &value.SchemaMin) != nil ||
		decodeValue(fields["schema_max"], &value.SchemaMax) != nil ||
		decodeValue(fields["accepted_at"], &value.AcceptedAt) != nil ||
		decodeValue(fields["operation_id"], &value.OperationID) != nil {
		return nil, false
	}
	return value, true
}

func decodeOptionalCandidateRelease(raw json.RawMessage) (*CandidateRelease, bool) {
	if bytes.Equal(raw, []byte("null")) {
		return nil, true
	}
	fields, err := decodeJSONObject(raw)
	if err != nil || (!exactFields(fields, "revision", "manifest_sha256", "schema_min", "schema_max", "prepared_at", "operation_id", "phase") &&
		!exactFields(fields, "revision", "manifest_sha256", "schema_min", "schema_max", "prepared_at", "operation_id", "purpose", "phase")) {
		return nil, false
	}
	value := &CandidateRelease{}
	if decodeValue(fields["revision"], &value.Revision) != nil ||
		decodeValue(fields["manifest_sha256"], &value.ManifestSHA256) != nil ||
		decodeValue(fields["schema_min"], &value.SchemaMin) != nil ||
		decodeValue(fields["schema_max"], &value.SchemaMax) != nil ||
		decodeValue(fields["prepared_at"], &value.PreparedAt) != nil ||
		decodeValue(fields["operation_id"], &value.OperationID) != nil ||
		decodeValue(fields["phase"], &value.Phase) != nil {
		return nil, false
	}
	if purpose, ok := fields["purpose"]; ok && decodeValue(purpose, &value.Purpose) != nil {
		return nil, false
	}
	return value, true
}

func validReleaseState(state ReleaseState, requireDigest bool) bool {
	if state.Version != ReleaseStateVersion || (requireDigest && !validDigest(state.Digest)) {
		return false
	}
	if state.Generation == 0 {
		return state.Current == nil && state.Previous == nil && state.Candidate == nil
	}
	if state.Current == nil {
		return state.Previous == nil && validCandidateRelease(state.Candidate)
	}
	if !validReleaseRecord(state.Current) || (state.Previous != nil && !validReleaseRecord(state.Previous)) || (state.Candidate != nil && !validCandidateRelease(state.Candidate)) {
		return false
	}
	if state.Previous != nil && !state.Previous.AcceptedAt.Before(state.Current.AcceptedAt) {
		return false
	}
	if state.Candidate != nil && state.Candidate.PreparedAt.Before(state.Current.AcceptedAt) {
		return false
	}
	return releaseIdentitiesDistinct(state.Current, state.Previous, state.Candidate)
}

func validReleaseRecord(value *ReleaseRecord) bool {
	return value != nil && validRevision(value.Revision) && validDigest(value.ManifestSHA256) &&
		validSchemaRange(value.SchemaMin, value.SchemaMax) && validCanonicalTimestamp(value.AcceptedAt) && validOperationID(value.OperationID)
}

func validCandidateRelease(value *CandidateRelease) bool {
	return value != nil && validRevision(value.Revision) && validDigest(value.ManifestSHA256) &&
		validSchemaRange(value.SchemaMin, value.SchemaMax) && validCanonicalTimestamp(value.PreparedAt) && validOperationID(value.OperationID) &&
		(value.Purpose == "" || value.Purpose == CandidatePurposeRestore) &&
		(value.Phase == CandidatePhasePrepared || value.Phase == CandidatePhaseSwitched || value.Phase == CandidatePhaseForward || value.Phase == CandidatePhaseReady)
}

func validSchemaRange(minimum, maximum uint32) bool {
	return minimum > 0 && minimum <= maximum
}

func validCanonicalTimestamp(value time.Time) bool {
	return !value.IsZero() && value.Location() == time.UTC && value.Format(time.RFC3339Nano) == value.UTC().Format(time.RFC3339Nano)
}

func releaseIdentitiesDistinct(current, previous *ReleaseRecord, candidate *CandidateRelease) bool {
	if current == nil {
		return previous == nil && candidate != nil
	}
	if previous != nil && (current.Revision == previous.Revision || current.ManifestSHA256 == previous.ManifestSHA256 || current.OperationID == previous.OperationID) {
		return false
	}
	if candidate == nil {
		return true
	}
	if current.Revision == candidate.Revision || current.ManifestSHA256 == candidate.ManifestSHA256 || current.OperationID == candidate.OperationID {
		return false
	}
	// A candidate may deliberately reuse a previously accepted artifact for a
	// rollback, but it is always a fresh setup operation.
	return previous == nil || previous.OperationID != candidate.OperationID
}

// ValidateReleaseStateSuccessor proves that two sealed snapshots are adjacent
// states in the narrow release-activation protocol. It does not read, write,
// or compare filesystem state; the later CAS adapter must call it before a
// durable generation write.
func ValidateReleaseStateSuccessor(previous, next ReleaseState) error {
	if !sealedReleaseState(previous) || !sealedReleaseState(next) || previous.Generation == ^uint64(0) || next.Generation != previous.Generation+1 {
		return ErrInvalidReleaseStateSuccessor
	}
	if previous.Generation == 0 {
		if next.Current == nil && next.Previous == nil && next.Candidate != nil && next.Candidate.Phase == CandidatePhasePrepared {
			return nil
		}
		return ErrInvalidReleaseStateSuccessor
	}
	if previous.Candidate == nil {
		if previous.Current == nil || !releaseRecordEqual(previous.Current, next.Current) || !releaseRecordEqual(previous.Previous, next.Previous) ||
			next.Candidate == nil || next.Candidate.Phase != CandidatePhasePrepared {
			return ErrInvalidReleaseStateSuccessor
		}
		return nil
	}

	if next.Candidate != nil {
		if !releaseRecordEqual(previous.Current, next.Current) || !releaseRecordEqual(previous.Previous, next.Previous) ||
			!candidateEqualExceptPhase(previous.Candidate, next.Candidate) || !nextCandidatePhase(previous.Candidate.Phase, next.Candidate.Phase) {
			return ErrInvalidReleaseStateSuccessor
		}
		return nil
	}

	if previous.Candidate.Phase == CandidatePhaseReady && candidateAccepted(previous, next) {
		return nil
	}
	if previous.Candidate.Phase == CandidatePhasePrepared && previous.Current != nil &&
		releaseRecordEqual(previous.Current, next.Current) && releaseRecordEqual(previous.Previous, next.Previous) {
		// Only a prepared candidate can be abandoned without changing current.
		// Once current may have been switched, dropping the candidate would strand
		// the current-release link without durable reconciliation authority.
		return nil
	}
	return ErrInvalidReleaseStateSuccessor
}

// ValidateReleaseStateRecoverySuccessor proves the one state write that clears
// an interrupted switched or ready candidate after recovery has restored the
// accepted current release. It is deliberately separate from ordinary
// activation: callers supply no operation ID and must derive recovery authority
// only from previous.Candidate.OperationID.
//
// This function validates state snapshots only. A future root-held setup-lock
// recovery adapter must already have verified and durably restored
// CurrentReleaseLink to previous.Current before it calls this predicate.
func ValidateReleaseStateRecoverySuccessor(previous, next ReleaseState) error {
	if !sealedReleaseState(previous) || !sealedReleaseState(next) || previous.Generation == ^uint64(0) ||
		next.Generation != previous.Generation+1 || previous.Current == nil || previous.Candidate == nil ||
		(previous.Candidate.Phase != CandidatePhaseSwitched && previous.Candidate.Phase != CandidatePhaseReady) ||
		next.Candidate != nil || !releaseRecordEqual(previous.Current, next.Current) || !releaseRecordEqual(previous.Previous, next.Previous) {
		return ErrInvalidReleaseStateSuccessor
	}
	return nil
}

func sealedReleaseState(state ReleaseState) bool {
	_, err := MarshalReleaseState(state)
	return err == nil
}

func nextCandidatePhase(previous, next CandidatePhase) bool {
	return (previous == CandidatePhasePrepared && next == CandidatePhaseSwitched) ||
		(previous == CandidatePhaseSwitched && (next == CandidatePhaseForward || next == CandidatePhaseReady)) ||
		(previous == CandidatePhaseForward && next == CandidatePhaseReady)
}

func releaseRecordEqual(first, second *ReleaseRecord) bool {
	if first == nil || second == nil {
		return first == second
	}
	return first.Revision == second.Revision && first.ManifestSHA256 == second.ManifestSHA256 &&
		first.SchemaMin == second.SchemaMin && first.SchemaMax == second.SchemaMax &&
		first.AcceptedAt.Equal(second.AcceptedAt) && first.OperationID == second.OperationID
}

func candidateEqualExceptPhase(first, second *CandidateRelease) bool {
	return first != nil && second != nil && first.Revision == second.Revision && first.ManifestSHA256 == second.ManifestSHA256 &&
		first.SchemaMin == second.SchemaMin && first.SchemaMax == second.SchemaMax && first.PreparedAt.Equal(second.PreparedAt) &&
		first.OperationID == second.OperationID && first.Purpose == second.Purpose
}

func candidateAccepted(previous, next ReleaseState) bool {
	if previous.Candidate == nil || next.Current == nil || next.Candidate != nil || !releaseRecordEqual(next.Previous, previous.Current) {
		return false
	}
	candidate := previous.Candidate
	current := next.Current
	return current.Revision == candidate.Revision && current.ManifestSHA256 == candidate.ManifestSHA256 &&
		current.SchemaMin == candidate.SchemaMin && current.SchemaMax == candidate.SchemaMax && current.OperationID == candidate.OperationID &&
		!current.AcceptedAt.Before(candidate.PreparedAt)
}
