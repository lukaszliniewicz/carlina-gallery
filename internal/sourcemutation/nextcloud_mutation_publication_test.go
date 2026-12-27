//go:build integration

package sourcemutation

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// testNextcloudMutationPublication is deliberately test-only. Production DAV
// adapters must return the source-owned exact-origin witness instead.
type testNextcloudMutationPublication struct{}

func (testNextcloudMutationPublication) Publish(context.Context, pgx.Tx) error { return nil }

func testNextcloudMutationExecution(evidence NextcloudMutationEvidence) NextcloudMutationExecution {
	return NextcloudMutationExecution{
		Evidence:    evidence,
		Publication: testNextcloudMutationPublication{},
	}
}

type failingTestNextcloudMutationPublication struct{ err error }

func (publication failingTestNextcloudMutationPublication) Publish(context.Context, pgx.Tx) error {
	return publication.err
}

func failingTestNextcloudMutationExecution(evidence NextcloudMutationEvidence, err error) NextcloudMutationExecution {
	return NextcloudMutationExecution{
		Evidence:    evidence,
		Publication: failingTestNextcloudMutationPublication{err: err},
	}
}
