//go:build integration

package sourcemutation

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/retention"
)

func TestAFailedRestoreLeavesThePhotoInTheTrash(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)
	photo := insertNextcloudMutationFixture(t, ctx, pool, "failed-restore")
	operations := photoOperations{t: t, ctx: ctx, pool: pool, repository: repository, jobs: jobRepository, photo: photo}
	operations.run(operations.request(Trash, 0), holdTerminalAdapter{})

	restore := operations.request(Restore, 2)
	processor, err := NewProcessor(repository, holdTerminalAdapter{})
	if err != nil {
		t.Fatal(err)
	}
	job := claimNextcloudMutationJob(t, ctx, pool, jobRepository, restore, "failed-restore")
	if _, err := processor.FailSourceMutation(ctx, job, jobs.Failure{Code: "source.preflight_failed", Message: "not reachable"}); err != nil {
		t.Fatal(err)
	}
	status, err := repository.Status(ctx, photo.Actor, photo.AssetID)
	if err != nil || status.LifecycleState != Trashed {
		t.Fatalf("Status() after a failed restore = %+v, %v, want a photo in the trash", status, err)
	}
	page, err := repository.Trash(ctx, photo.Actor, TrashOptions{Limit: 10})
	if err != nil || len(page.Items) != 1 || page.Items[0].AssetID != photo.AssetID {
		t.Fatalf("Trash() after a failed restore = %+v, %v", page, err)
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
	operations.run(operations.request(Restore, 4), holdTerminalAdapter{})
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

func (o photoOperations) request(operation Operation, generation int64) (mutationID string) {
	o.t.Helper()
	status, err := o.repository.Apply(o.ctx, o.photo.Actor, Input{
		AssetID: o.photo.AssetID, ExpectedRevisionID: o.photo.RevisionID, ExpectedGeneration: generation,
		Operation: operation, IdempotencyKey: fmt.Sprintf("%s-%d", operation, generation),
	})
	if err != nil || status.ActiveMutation == nil {
		o.t.Fatalf("request %s = %+v, %v", operation, status, err)
	}
	return status.ActiveMutation.MutationID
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
