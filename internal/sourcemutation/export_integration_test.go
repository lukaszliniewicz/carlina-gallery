//go:build integration

package sourcemutation

import (
	"context"
	"testing"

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
	operations.run(operations.request(Trash, 0), holdTerminalAdapter{})
	photo := operations.photo
	return TrashedPhoto{Pool: operations.pool, AssetID: photo.AssetID, ObjectID: photo.ObjectID, GrantID: photo.GrantID,
		ConnectorID: photo.ConnectorID, UserID: photo.UserID, Session: photo.Actor.SessionID, operations: operations}
}

// AskForRestore is somebody taking the photo out of the trash.
func (photo TrashedPhoto) AskForRestore() { photo.operations.request(Restore, 2) }

// GiveUpRestore asks Nextcloud for the photo and finds it nowhere.
func (photo TrashedPhoto) GiveUpRestore(ctx context.Context, t *testing.T) {
	t.Helper()
	mutation := photo.operations.request(Restore, 2)
	nowhere := &answeringNextcloud{answers: []error{ErrRemoteTruthUncertain}, publication: testNextcloudMutationPublication{}, lookErr: ErrNoRemoteTrace}
	photo.operations.run(mutation, nowhere)
	letTheRequestAge(t, ctx, photo.Pool, mutation)
	photo.operations.run(mutation, nowhere)
	photo.operations.assertOutcome(mutation, outcome{state: Trashed, reason: "source.outcome_unknown", remote: "given_up"})
}
