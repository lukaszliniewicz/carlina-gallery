package catalog

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

func TestRevisionSourceInputRequestValidation(t *testing.T) {
	request := SourceInputRequest{
		SourceCacheRequest: SourceCacheRequest{
			MaterializationID: "123e4567-e89b-42d3-a456-426614174000",
			SourceObjectID:    "123e4567-e89b-42d3-a456-426614174001",
			AssetID:           "123e4567-e89b-42d3-a456-426614174002",
			LibraryID:         "123e4567-e89b-42d3-a456-426614174003",
			BackendKey:        "source-local",
			Version:           "128 v1 image/jpeg",
			Bytes:             128,
			MediaType:         "image/jpeg",
			Filename:          "source.jpg",
		},
		RevisionID:          "123e4567-e89b-42d3-a456-426614174004",
		SHA256:              strings.Repeat("a", 64),
		SelectionPolicyID:   "123e4567-e89b-42d3-a456-426614174005",
		SelectionGeneration: 1,
		SelectionDigest:     strings.Repeat("b", 64),
	}
	if !validRevisionSourceInputRequest(request) {
		t.Fatal("valid source input request was rejected")
	}
	cases := map[string]func(*SourceInputRequest){
		"invalid revision":       func(value *SourceInputRequest) { value.RevisionID = "private/path" },
		"invalid backend":        func(value *SourceInputRequest) { value.BackendKey = "../store" },
		"zero bytes":             func(value *SourceInputRequest) { value.Bytes = 0 },
		"invalid source hash":    func(value *SourceInputRequest) { value.SHA256 = strings.Repeat("A", 64) },
		"invalid policy":         func(value *SourceInputRequest) { value.SelectionPolicyID = "policy" },
		"zero selection version": func(value *SourceInputRequest) { value.SelectionGeneration = 0 },
		"invalid selection hash": func(value *SourceInputRequest) { value.SelectionDigest = "secret" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			invalid := request
			mutate(&invalid)
			if validRevisionSourceInputRequest(invalid) {
				t.Fatal("invalid source input request was accepted")
			}
		})
	}
}

func TestRevisionSourceInputPublicMethodsRejectInvalidClosedInputs(t *testing.T) {
	validLease := jobs.Lease{
		JobID: "123e4567-e89b-42d3-a456-426614174010", WorkerID: "worker",
		Token: "123e4567-e89b-42d3-a456-426614174011",
	}
	if _, err := (*Repository)(nil).AcquireRevisionSourceInput(context.Background(), validLease,
		"123e4567-e89b-42d3-a456-426614174012"); !errors.Is(err, ErrInvalidSourceInput) {
		t.Fatalf("AcquireRevisionSourceInput(nil repository) error = %v, want ErrInvalidSourceInput", err)
	}
	if err := (*Repository)(nil).PublishReacquiredSourceInput(context.Background(), validLease, SourceInputRequest{}, SourceInputReservation{}); !errors.Is(err, ErrInvalidSourceInput) {
		t.Fatalf("PublishReacquiredSourceInput(nil repository) error = %v, want ErrInvalidSourceInput", err)
	}
}
