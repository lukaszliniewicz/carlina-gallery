package source

import (
	"context"
	"errors"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

func TestPreparationBatchLimitsRejectOutOfRangeBeforeDatabaseAccess(t *testing.T) {
	t.Parallel()
	repository := &Repository{}
	payload := PreparationJob{PreparationID: "00000000-0000-4000-8000-000000000001", RunRevision: 1, Sequence: 1}
	for _, batchSize := range []int{0, -1, maximumPreparationBatchSize + 1} {
		if _, err := repository.processPreparationBatch(context.Background(), jobs.Lease{}, payload, batchSize); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("processPreparationBatch(batchSize=%d) error = %v, want ErrInvalidInput", batchSize, err)
		}
	}
	if defaultPreparationBatchSize != 250 || maximumPreparationBatchSize != 1000 {
		t.Fatalf("preparation batch limits default=%d maximum=%d, want 250/1000",
			defaultPreparationBatchSize, maximumPreparationBatchSize)
	}
}

func TestSourceObjectNotMaterializableRemainsBrowserConflict(t *testing.T) {
	t.Parallel()
	err := errors.Join(ErrConflict, errSourceObjectNotMaterializable)
	if !errors.Is(err, ErrConflict) || !errors.Is(err, errSourceObjectNotMaterializable) {
		t.Fatalf("object eligibility error loses its conflict/sentinel identities: %v", err)
	}
}
