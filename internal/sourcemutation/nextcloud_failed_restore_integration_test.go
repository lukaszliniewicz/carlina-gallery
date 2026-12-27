//go:build integration

package sourcemutation

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/retention"
)

func TestAFailedRestoreLeavesThePhotoInTheTrash(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)
	photo := insertNextcloudMutationFixture(t, ctx, pool, "failed-restore")
	operations := photoOperations{t: t, ctx: ctx, pool: pool, repository: repository, jobs: jobRepository, photo: photo}
	operations.run(operations.request(Trash), holdTerminalAdapter{})

	restore := operations.request(Restore)
	processor, err := NewProcessor(repository, holdTerminalAdapter{})
	if err != nil {
		t.Fatal(err)
	}
	job := claimNextcloudMutationJob(t, ctx, pool, jobRepository, restore, "failed-restore")
	if _, err := processor.FailSourceMutation(ctx, job, jobs.Failure{Code: "source.preflight_failed", Message: "not reachable"}); err != nil {
		t.Fatal(err)
	}
	if photos := seen(t, ctx, pool, photo.mutationFixture); len(photos) != 1 || photos[0].State != string(Trashed) || photos[0].Fixed != "" {
		t.Fatalf("after a failed restore, the person sees %+v", photos)
	}
	keeper, err := retention.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := retention.Actor{UserID: photo.Actor.UserID, SessionID: photo.Actor.SessionID, CSRFHash: photo.Actor.CSRFHash, RequestID: "failed-restore"}
	if held, err := keeper.ApplyHold(ctx, actor, retention.HoldInput{
		AssetID: photo.AssetID, ExpectedRevisionID: photo.RevisionID, Operation: retention.ApplyHold, IdempotencyKey: "failed-restore",
	}); err != nil || !held.Held {
		t.Fatalf("ApplyHold() after a failed restore = %+v, %v", held, err)
	}
	operations.run(operations.request(Restore), holdTerminalAdapter{})
	if state := directLifecycleState(t, ctx, pool, photo.AssetID); state.state != string(Active) {
		t.Fatalf("after the second restore the photo is %s", state.state)
	}
}

// photoOperations trashes and restores one photo as a person and the worker do.
type photoOperations struct {
	t          *testing.T
	ctx        context.Context
	pool       *pgxpool.Pool
	repository *Repository
	jobs       *jobs.Repository
	photo      nextcloudMutationFixture
}

func (o photoOperations) request(operation Operation) (mutationID string) {
	o.t.Helper()
	move, err := begin(o.ctx, o.repository, o.photo.Actor, o.photo.AssetID, operation)
	if err != nil {
		o.t.Fatalf("request %s = %v", operation, err)
	}
	return move.mutationID
}

func (o photoOperations) run(mutationID string, nextcloud NextcloudMutationAdapter) {
	o.t.Helper()
	processor, err := NewProcessor(o.repository, nextcloud)
	if err != nil {
		o.t.Fatal(err)
	}
	job := claimNextcloudMutationJob(o.t, o.ctx, o.pool, o.jobs, mutationID, "photo-operations")
	if err := processor.ProcessSourceMutation(o.ctx, job); err != nil {
		o.t.Fatalf("process the mutation: %v", err)
	}
}
