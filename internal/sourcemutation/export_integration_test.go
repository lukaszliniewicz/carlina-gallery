//go:build integration

package sourcemutation

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TrashedPhoto is a photo that was moved to the trash of Nextcloud, for tests
// that also need package source.
type TrashedPhoto struct {
	Pool                                                     *pgxpool.Pool
	AssetID, ObjectID, GrantID, ConnectorID, UserID, Session string
	operations                                               photoOperations
}

func OpenTrashedPhoto(t *testing.T) TrashedPhoto {
	t.Helper()
	operations := openPhotoOperations(t, "scanned-again")
	operations.run(operations.request(Trash), holdTerminalAdapter{})
	photo := operations.photo
	return TrashedPhoto{Pool: operations.pool, AssetID: photo.AssetID, ObjectID: photo.ObjectID, GrantID: photo.GrantID,
		ConnectorID: photo.ConnectorID, UserID: photo.UserID, Session: photo.Actor.SessionID, operations: operations}
}

// GiveUpRestore asks Nextcloud for the photo and finds it nowhere.
func (photo TrashedPhoto) GiveUpRestore(ctx context.Context, t *testing.T) {
	t.Helper()
	mutation := photo.operations.request(Restore)
	nowhere := &answeringNextcloud{answers: []error{ErrRemoteTruthUncertain}, publication: testNextcloudMutationPublication{}, lookErr: ErrNoRemoteTrace}
	photo.operations.run(mutation, nowhere)
	letTheRequestAge(t, ctx, photo.Pool, mutation)
	photo.operations.run(mutation, nowhere)
	photo.operations.assertOutcome(mutation, outcome{state: Trashed, reason: "source.outcome_unknown", remote: "given_up"})
}

// AssertRestorable compares why the person cannot restore the photo, or that nothing
// keeps them from it.
func (photo TrashedPhoto) AssertRestorable(t *testing.T, when, reason string) {
	t.Helper()
	photos := seen(t, t.Context(), photo.Pool, photo.operations.photo.mutationFixture)
	if len(photos) != 1 || photos[0].State != string(Trashed) || photos[0].Fixed != reason {
		t.Fatalf("%s: the person sees %+v, want it in the trash with %q", when, photos, reason)
	}
	if reason == "" {
		return
	}
	if _, err := begin(t.Context(), photo.operations.repository, photo.operations.photo.Actor, photo.AssetID, Restore); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("%s: a restore = %v", when, err)
	}
}

// TrashAgain moves the photo to the trash once more, after it was back.
func (photo TrashedPhoto) TrashAgain() {
	photo.operations.run(photo.operations.request(Trash), holdTerminalAdapter{})
}

// Recorder writes down what a restore has brought back, as source.Coordinator does.
type Recorder interface {
	PlanRestoredMaterialization(context.Context, pgx.Tx, NextcloudMutationRequest, NextcloudMutationEvidence) error
}

type restoringNextcloud struct {
	holdTerminalAdapter
	recorder Recorder
}

func (adapter restoringNextcloud) PlanRestoredMaterialization(ctx context.Context, tx pgx.Tx, request NextcloudMutationRequest, evidence NextcloudMutationEvidence) error {
	return adapter.recorder.PlanRestoredMaterialization(ctx, tx, request, evidence)
}

// Restore brings the file back to the place where it was.
func (photo TrashedPhoto) Restore(recorder Recorder) {
	photo.operations.run(photo.operations.request(Restore), restoringNextcloud{recorder: recorder})
}
