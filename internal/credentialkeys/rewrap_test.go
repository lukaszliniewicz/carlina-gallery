package credentialkeys

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialpurpose"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

func TestDecodeRewrapPayloadStrictSchema(t *testing.T) {
	valid := `{"schema_version":1,"source_key_id":"credential-old","target_key_id":"credential-new","target_key_generation":2}`
	request, err := decodeRewrapPayload([]byte(valid))
	if err != nil {
		t.Fatalf("decode valid payload: %v", err)
	}
	if request.SourceKeyID != "credential-old" || request.TargetKeyID != "credential-new" || request.TargetKeyGeneration != 2 {
		t.Fatalf("decoded request = %#v", request)
	}

	for name, payload := range map[string]string{
		"empty":               "",
		"array":               `[]`,
		"unknown":             `{"schema_version":1,"source_key_id":"credential-old","target_key_id":"credential-new","target_key_generation":2,"other":true}`,
		"duplicate":           `{"schema_version":1,"source_key_id":"credential-old","source_key_id":"credential-other","target_key_id":"credential-new","target_key_generation":2}`,
		"trailing":            valid + ` true`,
		"wrong schema":        `{"schema_version":2,"source_key_id":"credential-old","target_key_id":"credential-new","target_key_generation":2}`,
		"fraction generation": `{"schema_version":1,"source_key_id":"credential-old","target_key_id":"credential-new","target_key_generation":2.5}`,
		"zero generation":     `{"schema_version":1,"source_key_id":"credential-old","target_key_id":"credential-new","target_key_generation":0}`,
		"same key":            `{"schema_version":1,"source_key_id":"credential-old","target_key_id":"credential-old","target_key_generation":2}`,
		"invalid source":      `{"schema_version":1,"source_key_id":"Credential-old","target_key_id":"credential-new","target_key_generation":2}`,
		"invalid target":      `{"schema_version":1,"source_key_id":"credential-old","target_key_id":"credential new","target_key_generation":2}`,
		"missing field":       `{"schema_version":1,"source_key_id":"credential-old","target_key_id":"credential-new"}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := decodeRewrapPayload([]byte(payload))
			if !errors.Is(err, ErrRewrapJobInvalid) {
				t.Fatalf("decode invalid payload = %v, want ErrRewrapJobInvalid", err)
			}
		})
	}
}

func TestDecodeRewrapPayloadRejectsOversizeAndRedactsIdentities(t *testing.T) {
	source := "source-secret-key"
	target := "target-secret-key"
	payload := `{"schema_version":1,"source_key_id":"` + source + `","target_key_id":"` + target + `","target_key_generation":0}`
	_, err := decodeRewrapPayload([]byte(payload))
	if !errors.Is(err, ErrRewrapJobInvalid) {
		t.Fatalf("decode malformed payload = %v, want ErrRewrapJobInvalid", err)
	}
	if message := fmt.Sprint(err); strings.Contains(message, source) || strings.Contains(message, target) {
		t.Fatalf("invalid payload error disclosed an identity: %q", message)
	}

	over := `{"schema_version":1,"source_key_id":"credential-old","target_key_id":"credential-new","target_key_generation":2,"padding":"` + strings.Repeat("x", maxRewrapPayloadBytes) + `"}`
	_, err = decodeRewrapPayload([]byte(over))
	if !errors.Is(err, ErrRewrapJobInvalid) {
		t.Fatalf("decode oversize payload = %v, want ErrRewrapJobInvalid", err)
	}
}

func TestDecodeRewrapJobRequiresClaimedRewrapJob(t *testing.T) {
	validPayload := []byte(`{"schema_version":1,"source_key_id":"credential-old","target_key_id":"credential-new","target_key_generation":2}`)
	valid := jobs.Job{
		ID: "job", Queue: rewrapQueue, Kind: rewrapKind, State: jobs.StateRunning,
		LeaseOwner: "worker", LeaseToken: "token", Payload: validPayload,
	}
	if _, err := decodeRewrapJob(valid); err != nil {
		t.Fatalf("decode claimed rewrap job: %v", err)
	}
	for name, mutate := range map[string]func(*jobs.Job){
		"queue": func(job *jobs.Job) { job.Queue = "other" },
		"kind":  func(job *jobs.Job) { job.Kind = "other" },
		"state": func(job *jobs.Job) { job.State = jobs.StateQueued },
		"id":    func(job *jobs.Job) { job.ID = "" },
		"owner": func(job *jobs.Job) { job.LeaseOwner = "" },
		"token": func(job *jobs.Job) { job.LeaseToken = "" },
	} {
		t.Run(name, func(t *testing.T) {
			job := valid
			mutate(&job)
			_, err := decodeRewrapJob(job)
			if !errors.Is(err, ErrRewrapJobInvalid) {
				t.Fatalf("decode job = %v, want ErrRewrapJobInvalid", err)
			}
		})
	}
}

func TestRewrapPublicValuesAndErrorsRemainRedacted(t *testing.T) {
	document := fmt.Sprintf("%#v", RewrapBatchResult{Processed: 2, Remaining: 1, Completed: false})
	for _, forbidden := range []string{"source_key", "target_key", "nonce", "ciphertext", "job_id"} {
		if strings.Contains(document, forbidden) {
			t.Fatalf("rewrap result disclosed %q: %s", forbidden, document)
		}
	}
	for _, err := range []error{ErrRewrapJobInvalid, ErrRewrapEnvelopeInvalid, ErrRewrapConflict} {
		message := err.Error()
		for _, forbidden := range []string{"credential-old", "credential-new", "nonce", "ciphertext", "job-id"} {
			if strings.Contains(message, forbidden) {
				t.Fatalf("rewrap error disclosed %q: %q", forbidden, message)
			}
		}
	}
}

func TestValidateRewrapAuthorityFailsClosed(t *testing.T) {
	active, err := identity.NewCredentialCipher("credential-new", bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	previous, err := identity.NewCredentialCipher("credential-old", bytes.Repeat([]byte{2}, 32))
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := identity.NewCredentialKeyring(active, previous)
	if err != nil {
		t.Fatal(err)
	}
	service := &Service{keyring: keyring}
	request := rewrapRequest{SourceKeyID: "credential-old", TargetKeyID: "credential-new", TargetKeyGeneration: 2}
	currentAuthority := authority{generation: 2, activeKeyID: "credential-new"}
	if err := service.validateRewrapAuthority(currentAuthority, request); err != nil {
		t.Fatalf("validate matching authority: %v", err)
	}
	for name, testCase := range map[string]struct {
		authority authority
		request   rewrapRequest
		want      error
	}{
		"generation": {
			authority: authority{generation: 3, activeKeyID: "credential-new"}, request: request, want: ErrGenerationConflict,
		},
		"durable target": {
			authority: authority{generation: 2, activeKeyID: "credential-other"}, request: request, want: ErrConfigurationMismatch,
		},
		"source not retained": {
			authority: currentAuthority, request: rewrapRequest{SourceKeyID: "credential-missing", TargetKeyID: "credential-new", TargetKeyGeneration: 2}, want: ErrSourceKeyUnavailable,
		},
	} {
		t.Run(name, func(t *testing.T) {
			if err := service.validateRewrapAuthority(testCase.authority, testCase.request); !errors.Is(err, testCase.want) {
				t.Fatalf("validate authority = %v, want %v", err, testCase.want)
			}
		})
	}
}

func TestRewrapPurposesAndWiping(t *testing.T) {
	installationID := "018f0a30-4af9-8f3e-8a0c-ef3ca6975f8e"
	slotID := "018f0a30-4af9-8f3e-8a0c-ef3ca6975f8f"
	connectorID := "018f0a30-4af9-8f3e-8a0c-ef3ca6975f90"
	flowID := "018f0a30-4af9-8f3e-8a0c-ef3ca6975f91"
	cleanupID := "018f0a30-4af9-8f3e-8a0c-ef3ca6975f92"
	expect := func(purpose string, err error) string { return mustPurpose(t, purpose, err) }
	for name, testCase := range map[string]struct {
		record rewrapRecord
		want   string
	}{
		"runtime": {
			record: rewrapRecord{class: rewrapClassRuntimeMaterial, primaryID: slotID, secondaryID: 4},
			want:   expect(credentialpurpose.RuntimeMaterial(slotID, 4)),
		},
		"connector": {
			record: rewrapRecord{class: rewrapClassConnectorCredential, purposeKeyID: connectorID},
			want:   expect(credentialpurpose.NextcloudConnector(connectorID)),
		},
		"flow": {
			record: rewrapRecord{class: rewrapClassNextcloudFlow, primaryID: flowID},
			want:   expect(credentialpurpose.NextcloudFlow(flowID)),
		},
		"cleanup": {
			record: rewrapRecord{class: rewrapClassNextcloudCleanup, primaryID: cleanupID},
			want:   expect(credentialpurpose.NextcloudCleanup(cleanupID)),
		},
		"attestation": {
			record: rewrapRecord{class: rewrapClassAttestation, primaryID: installationID, secondaryID: 2, purposeKeyID: "credential-new"},
			want:   expect(credentialpurpose.GenerationAttestation(installationID, 2, "credential-new")),
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := rewrapPurpose(&testCase.record)
			if err != nil || got != testCase.want {
				t.Fatalf("rewrap purpose = %q, %v; want %q", got, err, testCase.want)
			}
		})
	}
	nonce, ciphertext := []byte{1, 2, 3}, []byte{4, 5, 6}
	records := rewrapRecords{{nonce: nonce, ciphertext: ciphertext}}
	records.Wipe()
	if !bytes.Equal(nonce, []byte{0, 0, 0}) || !bytes.Equal(ciphertext, []byte{0, 0, 0}) {
		t.Fatalf("rewrap record secret buffers were not wiped: nonce=%v ciphertext=%v", nonce, ciphertext)
	}
}

func TestRewrapRecordClassifiesTamperedAndUnknownEnvelopes(t *testing.T) {
	active, err := identity.NewCredentialCipher("credential-new", bytes.Repeat([]byte{3}, 32))
	if err != nil {
		t.Fatal(err)
	}
	previous, err := identity.NewCredentialCipher("credential-old", bytes.Repeat([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := identity.NewCredentialKeyring(active, previous)
	if err != nil {
		t.Fatal(err)
	}
	service := &Service{keyring: keyring}
	request := rewrapRequest{SourceKeyID: "credential-old", TargetKeyID: "credential-new", TargetKeyGeneration: 2}
	for name, record := range map[string]rewrapRecord{
		"tampered": {
			class: rewrapClassNextcloudFlow, primaryID: "018f0a30-4af9-8f3e-8a0c-ef3ca6975f91",
			keyID: "credential-old", nonce: bytes.Repeat([]byte{1}, 12), ciphertext: bytes.Repeat([]byte{2}, 17),
		},
		"unknown key": {
			class: rewrapClassNextcloudFlow, primaryID: "018f0a30-4af9-8f3e-8a0c-ef3ca6975f91",
			keyID: "credential-missing", nonce: bytes.Repeat([]byte{1}, 12), ciphertext: bytes.Repeat([]byte{2}, 17),
		},
	} {
		t.Run(name, func(t *testing.T) {
			if err := service.rewrapRecord(context.Background(), nil, request, &record); !errors.Is(err, ErrRewrapEnvelopeInvalid) {
				t.Fatalf("rewrap record = %v, want ErrRewrapEnvelopeInvalid", err)
			}
		})
	}
}

func mustPurpose(t *testing.T, purpose string, err error) string {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	return purpose
}
