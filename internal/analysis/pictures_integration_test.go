//go:build integration

package analysis

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// executor returns somebody who may analyse the library with pictures of one size.
func (f *analysisFixture) executor(t *testing.T, picture media.PreviewSize) Actor {
	t.Helper()
	issued, err := f.repo.IssueAccess(f.ctx, f.fx.Actor.UserID, AccessSpec{
		LibraryID: f.fx.LibraryID, Destination: "synthetic test executor", Picture: picture, ApproveExternal: true, AllowManaged: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	actor, err := ActorForToken(issued.Token)
	if err != nil {
		t.Fatal(err)
	}
	return actor
}

func (f *analysisFixture) start(t *testing.T, actor Actor) Run {
	t.Helper()
	run, err := f.repo.CreateRun(f.ctx, actor, CreateRunInput{RequestKey: "pictures", AssetIDs: f.assets, Model: "synthetic-v1", Components: []Component{Caption}})
	if err != nil {
		t.Fatal(err)
	}
	return run
}

// give replaces the preview of a photo and returns its ID.
func (f *analysisFixture) give(t *testing.T, index int, size media.PreviewSize, content string) (previewID string) {
	t.Helper()
	if err := pgx.BeginFunc(f.ctx, f.pool, func(tx pgx.Tx) (err error) {
		previewID, err = testsupport.InsertPreview(f.ctx, tx, f.revisions[index], string(size), content)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return previewID
}

func (f *analysisFixture) take(t *testing.T, actor Actor, run Run, key string) Batch {
	t.Helper()
	batch, err := f.repo.Claim(f.ctx, actor, ClaimInput{RunID: run.ID, RequestKey: key, WorkerID: "worker"})
	if err != nil {
		t.Fatal(err)
	}
	return batch
}

func (f *analysisFixture) exec(t *testing.T, statement string, arguments ...any) {
	t.Helper()
	if _, err := f.pool.Exec(f.ctx, statement, arguments...); err != nil {
		t.Fatal(err)
	}
}

func TestAnalysisWaitsForThePictureItAskedFor(t *testing.T) {
	f := newAnalysisFixture(t, 2)
	actor := f.executor(t, media.PreviewLarge)
	page, err := f.repo.ListAssets(f.ctx, actor, AssetListInput{})
	if err != nil || len(page.Assets) != 2 || page.Assets[0].InputReady || page.Assets[1].InputReady {
		t.Fatalf("photos with a medium preview only = %+v, %v", page, err)
	}
	run := f.start(t, actor)
	if run.Picture != media.PreviewLarge || run.State != "active" || run.Counts.Queued != 2 {
		t.Fatalf("run = %+v", run)
	}
	var asked int
	if err := f.pool.QueryRow(f.ctx, `
		SELECT count(*) FROM carlina.jobs
		WHERE kind = $1 AND state = 'queued' AND priority = $2 AND payload @> '{"large": true}'`,
		previews.JobKind, previews.PriorityAI).Scan(&asked); err != nil || asked != 2 {
		t.Fatalf("%d large previews asked for, %v", asked, err)
	}
	for _, key := range []string{"early", "still-early"} {
		if batch := f.take(t, actor, run, key); len(batch.Items) != 0 || batch.Complete || batch.Reason != "waiting" {
			t.Fatalf("claim without pictures = %+v", batch)
		}
	}
	f.give(t, 1, media.PreviewLarge, "a large picture")
	batch := f.take(t, actor, run, "one-picture")
	if len(batch.Items) != 1 || batch.Items[0].AssetID != f.assets[1] || batch.Items[0].Attempt != 1 || batch.Items[0].InputBytes != int64(len("a large picture")) {
		t.Fatalf("claim with one picture = %+v", batch)
	}
	if _, err := f.repo.Submit(f.ctx, actor, submissionFor(batch, "submit", "done")); err != nil {
		t.Fatal(err)
	}
	f.give(t, 0, media.PreviewLarge, "the other picture")
	if batch := f.take(t, actor, run, "other-picture"); len(batch.Items) != 1 || batch.Items[0].AssetID != f.assets[0] || batch.Items[0].Attempt != 1 {
		t.Fatalf("claim of the photo that waited = %+v", batch)
	}
}

func TestAnalysisGetsTheSizeItAskedFor(t *testing.T) {
	f := newAnalysisFixture(t, 1)
	for size, content := range map[media.PreviewSize]string{media.PreviewMedium: "medium picture", media.PreviewLarge: "a rather large picture"} {
		f.give(t, 0, size, content)
	}
	for size, length := range map[media.PreviewSize]int{media.PreviewMedium: len("medium picture"), media.PreviewLarge: len("a rather large picture")} {
		actor := f.executor(t, size)
		run := f.start(t, actor)
		manifest, err := f.repo.GetManifest(f.ctx, actor, run.ID)
		if err != nil || manifest.Picture != size {
			t.Fatalf("manifest for %s = %q, %v", size, manifest.Picture, err)
		}
		if batch := f.take(t, actor, run, "claim"); len(batch.Items) != 1 || batch.Items[0].InputBytes != int64(length) {
			t.Fatalf("claim for %s = %+v", size, batch)
		}
	}
}

func TestAnalysisGoesOnWhenPreviewsAreMadeAgain(t *testing.T) {
	f := newAnalysisFixture(t, 1)
	run := f.run(t, "again", Caption)
	batch := f.claim(t, run, "claim")
	item := batch.Items[0]
	request := InputRequest{RunID: run.ID, BatchID: batch.ID, ItemID: item.ID, LeaseToken: item.LeaseToken, InputSHA256: item.InputSHA256}
	before, err := f.repo.AuthorizeInput(f.ctx, f.actor, request)
	if err != nil {
		t.Fatal(err)
	}
	replacement := f.give(t, 0, media.PreviewMedium, "made again")
	after, err := f.repo.AuthorizeInput(f.ctx, f.actor, request)
	if err != nil || after != before || after.Picture.ID == replacement {
		t.Fatalf("picture of the claim = %+v, %v, want %+v", after, err, before)
	}
	if _, err := f.repo.Submit(f.ctx, f.actor, submissionFor(batch, "submit", "done")); err != nil {
		t.Fatal(err)
	}
	if got, err := f.repo.GetRun(f.ctx, f.actor, run.ID); err != nil || got.State != "completed" {
		t.Fatalf("run = %+v, %v", got, err)
	}
}

func TestAnalysisEndsWithoutPicturesThatCannotBeUsed(t *testing.T) {
	f := newAnalysisFixture(t, 3)
	f.exec(t, `DELETE FROM carlina.previews WHERE revision_id = $1::uuid`, f.revisions[0])
	run := f.run(t, "failures", Caption)
	f.exec(t, `UPDATE carlina.jobs SET state = 'dead', finished_at = clock_timestamp() WHERE kind = $1`, previews.JobKind)
	f.exec(t, `UPDATE carlina.previews SET byte_length = $2 WHERE revision_id = $1::uuid`, f.revisions[1], MaxInputBytes+1)
	batch := f.take(t, f.actor, run, "claim")
	if len(batch.Items) != 1 || batch.Items[0].AssetID != f.assets[2] {
		t.Fatalf("claim = %+v", batch)
	}
	if _, err := f.repo.Submit(f.ctx, f.actor, submissionFor(batch, "submit", "done")); err != nil {
		t.Fatal(err)
	}
	got, err := f.repo.GetRun(f.ctx, f.actor, run.ID)
	if err != nil || got.State != "completed_with_failures" || got.Counts.Failed != 2 || got.Counts.Succeeded != 1 {
		t.Fatalf("run = %+v, %v", got, err)
	}
}

func TestDirectAnalysisReplacesAMissingFile(t *testing.T) {
	f, direct := directTestFixture(t, 1)
	folder := t.TempDir()
	var storeKey string
	if err := f.pool.QueryRow(f.ctx, `SELECT backend_key FROM carlina.stores WHERE store_id = $1::uuid`, f.fx.DerivativeStoreID).Scan(&storeKey); err != nil {
		t.Fatal(err)
	}
	store, err := storage.NewLocalStore(storeKey, folder)
	if err != nil {
		t.Fatal(err)
	}
	gallery, err := catalog.NewBrowserCatalog(f.pool, []storage.ObjectStore{store})
	if err != nil {
		t.Fatal(err)
	}
	if direct.shared, err = NewService(f.repo, gallery); err != nil {
		t.Fatal(err)
	}
	testsupport.WritePreviewFile(t, folder, f.give(t, 0, media.PreviewMedium, "first"), "first")
	run, err := direct.Create(f.ctx, f.human(), DirectRunInput{
		LibraryID: f.fx.LibraryID, RequestKey: "missing-file", AssetIDs: f.assets, ProviderKey: "direct-test-vertex",
		Picture: media.PreviewMedium, ApproveExternal: true, AllowManaged: true, Components: []Component{Caption},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(folder, "previews")); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := direct.directWorkerStep(f.ctx, "worker"); err != nil {
			t.Fatal(err)
		}
	}
	var state jobs.State
	var claims, failures int
	if err := f.pool.QueryRow(f.ctx, `
		SELECT job.state, job.attempt_count, job.failure_count FROM carlina.jobs AS job
		JOIN carlina.analysis_run_items AS item USING (job_id) WHERE item.run_id = $1::uuid`, run.Run.ID).Scan(&state, &claims, &failures); err != nil {
		t.Fatal(err)
	}
	if state != jobs.StateWaiting || claims != 1 || failures != 0 {
		t.Fatalf("photo without a file is %s after %d claims and %d failures", state, claims, failures)
	}
	testsupport.WritePreviewFile(t, folder, f.give(t, 0, media.PreviewMedium, "second"), "second")
	if err := direct.directWorkerStep(f.ctx, "worker"); err != nil {
		t.Fatal(err)
	}
	if got, err := direct.Get(f.ctx, f.human(), run.Run.ID); err != nil || got.Run.State != "completed" || got.Run.Counts.Succeeded != 1 {
		t.Fatalf("run = %+v, %v", got, err)
	}
}

func TestAnalysisRefusesOtherPictures(t *testing.T) {
	f := newAnalysisFixture(t, 1)
	_, err := f.repo.IssueAccess(f.ctx, f.fx.Actor.UserID, AccessSpec{
		LibraryID: f.fx.LibraryID, Destination: "synthetic test executor", Picture: media.PreviewSmall, ApproveExternal: true, AllowManaged: true,
	})
	if !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("access to small pictures: %v", err)
	}
}
