package faces

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/people"
)

// sortingTime is how long a job sorts before others get their turn.
const sortingTime = 20 * time.Second

// SortPeople gives the new faces of a library to people, until none is left or its
// time is over. In that case the job goes back into the queue.
func (repository *Repository) SortPeople(ctx context.Context, job jobs.Job) (ended jobs.Job, err error) {
	var wanted struct {
		LibraryID string `json:"library_id"`
	}
	if err := json.Unmarshal(job.Payload, &wanted); err != nil {
		return ended, errors.New("the job for people has no valid payload")
	}
	for done, end := false, time.Now().Add(sortingTime); !done && time.Now().Before(end); {
		done, err = database.Retry(ctx, func() (done bool, err error) {
			err = pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
				chosen, err := lockSettings(ctx, transaction)
				if err != nil {
					return err
				}
				done, err = people.SortSome(ctx, transaction, chosen.models()[0], wanted.LibraryID)
				return err
			})
			return done, err
		})
		if err != nil {
			return ended, err
		}
	}
	err = pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		// Whoever adds to the work holds the job until they are done, see people.Arrived.
		if _, err := repository.jobs.LockLiveLeaseTx(ctx, transaction, job.CurrentLease()); err != nil {
			return err
		}
		waiting, err := people.Waiting(ctx, transaction, wanted.LibraryID)
		if err != nil {
			return err
		}
		if waiting {
			ended, err = repository.jobs.ContinueTx(ctx, transaction, job.CurrentLease(),
				jobs.Failure{Code: "media.people_waiting", Message: "more faces are waiting", Retryable: true})
			return err
		}
		ended, err = repository.previews.Complete(ctx, transaction, job.CurrentLease())
		return err
	})
	if err != nil {
		return ended, fmt.Errorf("end a job for people: %w", err)
	}
	return ended, nil
}
