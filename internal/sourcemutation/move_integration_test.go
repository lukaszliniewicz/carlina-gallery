//go:build integration

package sourcemutation

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// begun is what a photo is like after somebody has asked to move it.
type begun struct {
	mutationID string
	state      LifecycleState
	generation int64
}

// begin does what photochanges does once it knows that the person may move the photo.
func begin(ctx context.Context, repository *Repository, actor Actor, assetID string, operation Operation) (begun, error) {
	return database.Retry(ctx, func() (move begun, err error) {
		err = pgx.BeginTxFunc(ctx, repository.pool, pgx.TxOptions{IsoLevel: pgx.Serializable}, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SELECT FROM carlina.assets WHERE asset_id = $1::uuid FOR UPDATE`, assetID); err != nil {
				return err
			}
			if err := repository.Begin(ctx, tx, actor, assetID, operation); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `
				SELECT lifecycle_mutation_id::text, state, lifecycle_generation FROM carlina.assets WHERE asset_id = $1::uuid`, assetID).
				Scan(&move.mutationID, &move.state, &move.generation)
		})
		return move, err
	})
}

// seen returns the photo as its person sees it, or nothing.
func seen(t *testing.T, ctx context.Context, pool *pgxpool.Pool, photo mutationFixture) (photos []photolist.Seen) {
	t.Helper()
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) (err error) {
		photos, err = photolist.See(ctx, tx, photo.UserID, []string{photo.AssetID})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return photos
}

// moved is a photo of the gallery, or of Nextcloud, that a test moves around.
type moved struct {
	*testing.T
	mutationFixture
	pool       *pgxpool.Pool
	repository *Repository
}

func (photo moved) in(change func(pgx.Tx) error) error {
	return pgx.BeginTxFunc(photo.Context(), photo.pool, pgx.TxOptions{IsoLevel: pgx.Serializable}, change)
}

func (photo moved) begin(operation Operation) (mutationID string, err error) {
	move, err := begin(photo.Context(), photo.repository, photo.Actor, photo.AssetID, operation)
	return move.mutationID, err
}

func (photo moved) takeBack() (back bool) {
	photo.Helper()
	if err := photo.in(func(tx pgx.Tx) (err error) {
		back, err = photo.repository.TakeBack(photo.Context(), tx, photo.AssetID)
		return err
	}); err != nil {
		photo.Fatal(err)
	}
	return back
}

// expect also looks for passwords that nobody needs any more.
func (photo moved) expect(what string, want LifecycleState) {
	photo.Helper()
	var held int
	if err := photo.pool.QueryRow(photo.Context(), `
		SELECT count(*) FROM carlina.nextcloud_mutation_credential_holds WHERE released_at IS NULL`).Scan(&held); err != nil {
		photo.Fatal(err)
	}
	if got := directLifecycleState(photo.T, photo.Context(), photo.pool, photo.AssetID); got.state != string(want) || held != 0 {
		photo.Fatalf("%s: %+v, want %s, %d passwords are held", what, got, want, held)
	}
}

// Whoever moves a photo to the trash and wants it back at once does not wait for
// Nextcloud, as long as nobody has asked it for anything.
func TestAMoveThatHasNotBegunIsTakenBack(t *testing.T) {
	for name, insert := range map[string]func(*testing.T, context.Context, *pgxpool.Pool, string) mutationFixture{
		"kept by the gallery": insertMutationFixture,
		"in Nextcloud": func(t *testing.T, ctx context.Context, pool *pgxpool.Pool, label string) mutationFixture {
			return insertNextcloudMutationFixture(t, ctx, pool, label).mutationFixture
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, pool, repository, jobRepository := openMutationAcceptance(t)
			photo := moved{t, insert(t, ctx, pool, "take-back"), pool, repository}
			processor, err := NewProcessor(repository, &acceptanceNextcloudAdapter{restoreMediaType: "image/heic"})
			if err != nil {
				t.Fatal(err)
			}
			for _, test := range []struct {
				operation    Operation
				before, then LifecycleState
			}{{Trash, Active, Trashed}, {Restore, Trashed, Active}} {
				operation := string(test.operation)
				mutationID, err := photo.begin(test.operation)
				if err != nil || !photo.takeBack() {
					t.Fatalf("%s is not taken back, %v", operation, err)
				}
				photo.expect(operation+" taken back", test.before)
				var state string
				if err := pool.QueryRow(ctx, `SELECT state FROM carlina.jobs WHERE idempotency_key = 'source.mutation.' || $1`, mutationID).Scan(&state); err != nil || state != "cancelled" {
					t.Fatalf("the job is %s, %v", state, err)
				}
				if photo.takeBack() {
					t.Fatalf("%s is taken back twice", operation)
				}

				if mutationID, err = photo.begin(test.operation); err != nil {
					t.Fatal(err)
				}
				job := claimExactMutationJob(t, ctx, pool, jobRepository, mutationID, operation)
				if photo.takeBack() {
					t.Fatalf("%s is taken back from a worker", operation)
				}
				if err := processor.ProcessSourceMutation(ctx, job); err != nil {
					t.Fatal(err)
				}
				photo.expect(operation+" done", test.then)
			}

			// Nobody has looked at the file since it came back from the trash.
			if _, err := photo.begin(Trash); name == "in Nextcloud" && !errors.Is(err, ErrUnsupported) {
				t.Errorf("move a file that has just come back: %v", err)
			}
		})
	}
}

// Nobody knows whether Nextcloud has got a request that was on its way when the
// gallery stopped, although the job waits for the next worker.
func TestAMoveThatNextcloudMayKnowIsNotTakenBack(t *testing.T) {
	ctx, pool, repository, _ := openMutationAcceptance(t)
	photo := moved{t, insertNextcloudMutationFixture(t, ctx, pool, "sent").mutationFixture, pool, repository}
	mutationID, err := photo.begin(Trash)
	if err != nil {
		t.Fatal(err)
	}
	testsupport.Change(t, pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}
		changed, err := tx.Exec(ctx, `
			UPDATE carlina.nextcloud_mutation_remote_states SET state = 'request_started', request_started_at = now(), request_started_attempt = 1,
				request_started_lease_token = gen_random_uuid(), request_started_job_id = (SELECT job_id FROM carlina.jobs WHERE idempotency_key = 'source.mutation.' || $1)
			WHERE mutation_id = $1::uuid`, mutationID)
		if err == nil && changed.RowsAffected() != 1 {
			t.Error("the move has no state")
		}
		return err
	})
	if photo.takeBack() {
		t.Error("it is taken back")
	}
}
