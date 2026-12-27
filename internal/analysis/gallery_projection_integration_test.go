//go:build integration

package analysis

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
)

func galleryProjectionFixture(t *testing.T, n int) (*analysisFixture, *directService) {
	t.Helper()
	return directTestFixture(t, n)
}

func galleryPublish(t *testing.T, f *analysisFixture, key string, assetIDs []string, payloads map[Component]json.RawMessage) Run {
	t.Helper()
	components := []Component{}
	for _, c := range componentOrder {
		if _, ok := payloads[c]; ok {
			components = append(components, c)
		}
	}
	run, e := f.repo.CreateRun(f.ctx, f.actor, CreateRunInput{RequestKey: key, AssetIDs: assetIDs, Model: "synthetic-v1", Components: components})
	if e != nil {
		t.Fatal(e)
	}
	for {
		b, e := f.repo.Claim(f.ctx, f.actor, ClaimInput{RunID: run.ID, RequestKey: key + "-claim-" + string(rune('a'+run.Counts.Succeeded)), WorkerID: "gallery-projection-fixture"})
		if e != nil {
			t.Fatal(e)
		}
		if len(b.Items) == 0 {
			break
		}
		in := SubmitInput{RunID: run.ID, BatchID: b.ID, BatchToken: b.Token, RequestKey: key + "-submit-" + b.ID, Items: []ItemSubmission{}}
		for _, i := range b.Items {
			in.Items = append(in.Items, ItemSubmission{ItemID: i.ID, LeaseToken: i.LeaseToken, InputSHA256: i.InputSHA256, Components: payloads})
		}
		if _, e = f.repo.Submit(f.ctx, f.actor, in); e != nil {
			t.Fatal(e)
		}
		run, e = f.repo.GetRun(f.ctx, f.actor, run.ID)
		if e != nil {
			t.Fatal(e)
		}
		if run.Counts.Queued+run.Counts.Running == 0 {
			break
		}
	}
	return run
}

func galleryRead(t *testing.T, f *analysisFixture, index int) GalleryAssetAnalysis {
	t.Helper()
	out, e := f.repo.AssetAnalysis(f.ctx, f.human(), ReviewTarget{AssetID: f.assets[index], RevisionID: f.revisions[index]})
	if e != nil {
		t.Fatal(e)
	}
	return out
}
func galleryEpoch(t *testing.T, f *analysisFixture) int64 {
	t.Helper()
	var epoch int64
	if e := f.pool.QueryRow(f.ctx, `SELECT COALESCE((SELECT generation FROM carlina.library_analysis_projection_epochs WHERE library_id=$1::uuid),0)`, f.fx.LibraryID).Scan(&epoch); e != nil {
		t.Fatal(e)
	}
	return epoch
}

func TestGalleryAnalysisProjectionAgainstPostgreSQL(t *testing.T) {
	t.Run("latest usable fields and current taxonomy", func(t *testing.T) {
		f, direct := galleryProjectionFixture(t, 3)
		empty := galleryRead(t, f, 0)
		if empty.Generation != 0 || len(empty.Components) != 0 || len(empty.Tags) != 0 || empty.Components == nil || empty.Tags == nil {
			t.Fatal("missing projection is not honestly empty")
		}
		created, e := direct.Create(f.ctx, f.human(), DirectRunInput{LibraryID: f.fx.LibraryID, RequestKey: "gallery-direct", AssetIDs: []string{f.assets[0]}, ProviderKey: "direct-test-vertex", Picture: media.PreviewMedium, ApproveExternal: true, AllowManaged: true, Components: []Component{Caption}})
		if e != nil {
			t.Fatal(e)
		}
		if e = direct.directWorkerRun(f.ctx, "gallery-direct-worker", created.Run.ID); e != nil {
			t.Fatal(e)
		}
		out := galleryRead(t, f, 0)
		if out.Provenance[Caption].Executor != "direct" || out.Provenance[Caption].RunID != created.Run.ID || out.Provenance[Caption].Model != created.Run.Model || out.Provenance[Caption].PublishedAt.IsZero() {
			t.Fatal("direct publication provenance lost")
		}
		var photograph, person, subject, painting string
		for key, dest := range map[string]*string{"media.photograph": &photograph, "subject.person": &person, "subject": &subject, "media.painting": &painting} {
			if e = f.pool.QueryRow(f.ctx, `SELECT node_id::text FROM carlina.taxonomy_stable_nodes WHERE library_id=$1::uuid AND node_key=$2`, f.fx.LibraryID, key).Scan(dest); e != nil {
				t.Fatal(e)
			}
		}
		passive := galleryPublish(t, f, "gallery-passive", []string{f.assets[0]}, map[Component]json.RawMessage{
			Tags:      jsonBytes(TagPayload{Status: "ok", Assertions: []TagAssertion{{NodeID: photograph}, {NodeID: person}}, Proposals: []Proposal{{Label: "Never searchable proposal"}}}),
			OCR:       jsonBytes(OCRPayload{Status: "ok", Assessment: "readable", Text: "initial OCR needle", Languages: []string{"en"}}),
			Landmarks: jsonBytes(LandmarkPayload{Status: "ok", Candidates: []Landmark{{Name: "Forbidden place", Context: "direct"}, {Name: "Visible place", Context: "direct"}}}),
		})
		out = galleryRead(t, f, 0)
		if out.Provenance[OCR].RunID != passive.ID || out.Provenance[OCR].Executor != "passive" || out.Provenance[Caption].RunID != created.Run.ID || len(out.Tags) != 2 {
			t.Fatal("independent heads or passive provenance lost")
		}
		previousGeneration, epoch := out.Generation, galleryEpoch(t, f)
		galleryPublish(t, f, "gallery-failure", []string{f.assets[0]}, map[Component]json.RawMessage{Caption: json.RawMessage(`{"status":"not_assessed"}`), OCR: json.RawMessage(`{"status":"not_assessed"}`)})
		out = galleryRead(t, f, 0)
		if out.Provenance[Caption].RunID != created.Run.ID || out.Provenance[OCR].RunID != passive.ID || out.Generation <= previousGeneration || galleryEpoch(t, f) <= epoch {
			t.Fatal("later failure displaced usable success or lost projection epoch")
		}
		tagRepo, e := tags.NewRepository(f.pool)
		if e != nil {
			t.Fatal(e)
		}
		tagActor := tags.Actor{UserID: f.fx.Actor.UserID, SessionID: f.fx.Actor.SessionID, CSRFHash: f.fx.Actor.CSRFHash, RequestID: "gallery-current-taxonomy"}
		priorGeneration, epoch := out.Generation, galleryEpoch(t, f)
		if _, e = tagRepo.ApplyTaxonomy(f.ctx, tagActor, tags.TaxonomyInput{LibraryID: f.fx.LibraryID, ExpectedGeneration: 1, Operation: tags.TaxonomyRename, NodeID: person, Label: "Current renamed person", IdempotencyKey: "gallery-rename"}); e != nil {
			t.Fatal(e)
		}
		out = galleryRead(t, f, 0)
		found := false
		for _, tag := range out.Tags {
			if tag.NodeID == person && tag.Label == "Current renamed person" {
				found = true
			}
		}
		if !found || out.Generation != priorGeneration || galleryEpoch(t, f) != epoch {
			t.Fatal("rename needed a model projection rebuild")
		}
		var matches int
		if e = f.pool.QueryRow(f.ctx, `SELECT count(*) FROM carlina.gallery_effective_analysis_tags($1::uuid,$2::uuid[],$3::uuid,$4)`, f.fx.Actor.UserID, []string{f.fx.LibraryID}, f.assets[0], "%current renamed%").Scan(&matches); e != nil || matches != 1 {
			t.Fatalf("current-label text lookup=%d err=%v", matches, e)
		}
		if _, e = tagRepo.ApplyUserTags(f.ctx, tagActor, tags.UserTagInput{AssetID: f.assets[0], RevisionID: f.revisions[0], ExpectedTaxonomyGeneration: 2, Operation: tags.TagSet, NodeIDs: []string{painting}, IdempotencyKey: "gallery-human-media"}); e != nil {
			t.Fatal(e)
		}
		out = galleryRead(t, f, 0)
		for _, tag := range out.Tags {
			if tag.NodeID == photograph {
				t.Fatal("model media survived human media")
			}
		}
		corrected, suppressed := "Human corrected caption", ""
		review := ReviewInput{AssetID: f.assets[0], RevisionID: f.revisions[0], RequestKey: "gallery-review", CaptionOverride: &corrected, TextOverride: &suppressed, BlockedNodeIDs: []string{subject}, BlockedLandmarkNames: []string{"Forbidden place"}}
		if _, e = f.repo.WriteReview(f.ctx, f.human(), review); e != nil {
			t.Fatal(e)
		}
		out = galleryRead(t, f, 0)
		if !out.CanReview || out.Review.Generation != 1 || len(out.BlockedTags) != 1 || out.BlockedTags[0].NodeID != subject || out.Components[Caption].Source != "user" || out.Components[OCR].Status != "suppressed" || len(out.Tags) != 1 || out.Tags[0].Source != "user" {
			t.Fatal("effective review or source labels lost")
		}
		var searchText string
		if e = f.pool.QueryRow(f.ctx, `SELECT search_text FROM carlina.asset_analysis_projections WHERE asset_id=$1::uuid AND revision_id=$2::uuid`, f.assets[0], f.revisions[0]).Scan(&searchText); e != nil {
			t.Fatal(e)
		}
		if searchText != "Human corrected caption Visible place" {
			t.Fatalf("effective search text=%q", searchText)
		}
		galleryPublish(t, f, "gallery-rerun", []string{f.assets[0]}, map[Component]json.RawMessage{Caption: jsonBytes(CaptionPayload{Status: "ok", Text: "obsolete model caption"}), Landmarks: jsonBytes(LandmarkPayload{Status: "ok", Candidates: []Landmark{}})})
		out = galleryRead(t, f, 0)
		var places LandmarkPayload
		if json.Unmarshal(out.Components[Landmarks].Data, &places) != nil || len(places.Candidates) != 0 || out.Components[Caption].Source != "user" || out.Review.Generation != 1 {
			t.Fatal("empty successful landmark replacement or review persistence lost")
		}
		manual := "Manual-only caption"
		if _, e = f.repo.WriteReview(f.ctx, f.human(), ReviewInput{AssetID: f.assets[1], RevisionID: f.revisions[1], RequestKey: "gallery-manual", CaptionOverride: &manual}); e != nil {
			t.Fatal(e)
		}
		manualOut := galleryRead(t, f, 1)
		if manualOut.Components[Caption].Source != "user" || len(manualOut.Provenance) != 0 {
			t.Fatal("manual-only review invented provenance")
		}
		// Current membership reads are independent of external executor grants.
		if _, e = f.repo.RevokeAccess(f.ctx, f.fx.Actor.UserID, f.access.Context.AccessID); e != nil {
			t.Fatal(e)
		}
		galleryRead(t, f, 0)
		if _, e = f.repo.AssetAnalysis(f.ctx, f.human(), ReviewTarget{AssetID: f.assets[0], RevisionID: f.revisions[1]}); !errors.Is(e, ErrAccessDenied) {
			t.Fatalf("cross-revision access=%v", e)
		}
		forged := f.human()
		forged.CSRFHash = strings.Repeat("0", 64)
		if _, e = f.repo.AssetAnalysis(f.ctx, forged, ReviewTarget{AssetID: f.assets[0], RevisionID: f.revisions[0]}); !errors.Is(e, ErrAccessDenied) {
			t.Fatalf("forged session access=%v", e)
		}
		outsider := newAnalysisFixture(t, 1)
		if _, e = f.repo.AssetAnalysis(f.ctx, outsider.human(), ReviewTarget{AssetID: f.assets[0], RevisionID: f.revisions[0]}); !errors.Is(e, ErrAccessDenied) {
			t.Fatalf("cross-library membership access=%v", e)
		}
		if e = f.pool.QueryRow(f.ctx, `SELECT count(*) FROM carlina.gallery_effective_analysis_tags($1::uuid,$2::uuid[],$3::uuid)`, outsider.fx.Actor.UserID, []string{f.fx.LibraryID}, f.assets[0]).Scan(&matches); e != nil || matches != 0 {
			t.Fatalf("cross-library tag projection=%d err=%v", matches, e)
		}
		if _, e = f.pool.Exec(f.ctx, `UPDATE carlina.library_memberships SET role='viewer' WHERE user_id=$1::uuid AND library_id=$2::uuid`, f.fx.Actor.UserID, f.fx.LibraryID); e != nil {
			t.Fatal(e)
		}
		if out = galleryRead(t, f, 0); out.CanReview {
			t.Fatal("viewer review authority widened")
		}
		if _, e = f.repo.WriteReview(f.ctx, f.human(), ReviewInput{AssetID: f.assets[0], RevisionID: f.revisions[0], RequestKey: "viewer-write", ExpectedGeneration: 1}); !errors.Is(e, ErrAccessDenied) {
			t.Fatalf("viewer write=%v", e)
		}
		if _, e = f.pool.Exec(f.ctx, `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp(),membership_revision=membership_revision+1 WHERE user_id=$1::uuid AND library_id=$2::uuid`, f.fx.Actor.UserID, f.fx.LibraryID); e != nil {
			t.Fatal(e)
		}
		if _, e = f.repo.AssetAnalysis(f.ctx, f.human(), ReviewTarget{AssetID: f.assets[0], RevisionID: f.revisions[0]}); !errors.Is(e, ErrAccessDenied) {
			t.Fatalf("revoked membership access=%v", e)
		}
	})
	t.Run("atomic projection epochs and source fencing", func(t *testing.T) {
		f, _ := galleryProjectionFixture(t, 1)
		galleryPublish(t, f, "atomic", f.assets, map[Component]json.RawMessage{Caption: jsonBytes(CaptionPayload{Status: "ok", Text: "atomic published text"})})
		before, epoch := galleryRead(t, f, 0), galleryEpoch(t, f)
		tx, e := f.pool.Begin(f.ctx)
		if e != nil {
			t.Fatal(e)
		}
		defer tx.Rollback(f.ctx) //nolint:errcheck
		if e = refreshGalleryProjection(f.ctx, tx, f.fx.LibraryID, ReviewTarget{AssetID: f.assets[0], RevisionID: f.revisions[0]}); e != nil {
			t.Fatal(e)
		}
		var inside int64
		if e = tx.QueryRow(f.ctx, `SELECT generation FROM carlina.library_analysis_projection_epochs WHERE library_id=$1::uuid`, f.fx.LibraryID).Scan(&inside); e != nil || inside != epoch+1 {
			t.Fatalf("transactional epoch=%d err=%v", inside, e)
		}
		if e = tx.Rollback(f.ctx); e != nil {
			t.Fatal(e)
		}
		if galleryRead(t, f, 0).Generation != before.Generation || galleryEpoch(t, f) != epoch {
			t.Fatal("projection rollback left epoch or document changes")
		}
		for _, query := range []string{`DELETE FROM carlina.analysis_asset_component_heads WHERE asset_id=$1::uuid`, `UPDATE carlina.analysis_asset_component_heads SET generation=1 WHERE asset_id=$1::uuid`, `DELETE FROM carlina.asset_analysis_projections WHERE asset_id=$1::uuid`, `UPDATE carlina.asset_analysis_projections SET generation=1 WHERE asset_id=$1::uuid`, `UPDATE carlina.asset_analysis_projections SET generation=generation+1,component_generations='{}' WHERE asset_id=$1::uuid`} {
			if _, e = f.pool.Exec(f.ctx, query, f.assets[0]); e == nil {
				t.Fatal("projection identity/generation guard accepted rewrite")
			}
		}
		var current bool
		if e = f.pool.QueryRow(f.ctx, `SELECT carlina.analysis_projection_current(jsonb_populate_record(NULL::carlina.asset_analysis_projections,to_jsonb(p)||jsonb_build_object('review_generation',p.review_generation+1))) FROM carlina.asset_analysis_projections p WHERE asset_id=$1::uuid`, f.assets[0]).Scan(&current); e != nil || current {
			t.Fatalf("stale review witness accepted=%t err=%v", current, e)
		}
		if e = f.pool.QueryRow(f.ctx, `SELECT carlina.analysis_projection_current(jsonb_populate_record(NULL::carlina.asset_analysis_projections,to_jsonb(p)||jsonb_build_object('component_generations','{}'::jsonb))) FROM carlina.asset_analysis_projections p WHERE asset_id=$1::uuid`, f.assets[0]).Scan(&current); e != nil || current {
			t.Fatalf("stale component witness accepted=%t err=%v", current, e)
		}
		binding := f.localBinding(t, true)
		galleryRead(t, f, 0)
		if _, e = f.pool.Exec(f.ctx, `UPDATE carlina.source_bindings SET state='revoked' WHERE source_binding_id=$1::uuid`, binding); e != nil {
			t.Fatal(e)
		}
		if _, e = f.repo.AssetAnalysis(f.ctx, f.human(), ReviewTarget{AssetID: f.assets[0], RevisionID: f.revisions[0]}); !errors.Is(e, ErrAccessDenied) {
			t.Fatalf("revoked source access=%v", e)
		}
	})
	t.Run("explicit empty landmark review survives later publication", func(t *testing.T) {
		f, _ := galleryProjectionFixture(t, 1)
		galleryPublish(t, f, "landmark-before-clear", f.assets, map[Component]json.RawMessage{Landmarks: jsonBytes(LandmarkPayload{Status: "ok", Candidates: []Landmark{{Name: "Original landmark", Context: "direct"}}})})
		before := galleryRead(t, f, 0)
		empty := []string{}
		if _, e := f.repo.WriteReview(f.ctx, f.human(), ReviewInput{AssetID: f.assets[0], RevisionID: f.revisions[0], ExpectedGeneration: before.Review.Generation, RequestKey: "clear-all-landmarks", LandmarkOverride: &empty}); e != nil {
			t.Fatal(e)
		}
		assertCleared := func() {
			t.Helper()
			out := galleryRead(t, f, 0)
			if out.Review.Input.LandmarkOverride == nil || *out.Review.Input.LandmarkOverride == nil || len(*out.Review.Input.LandmarkOverride) != 0 {
				t.Fatal("persisted review lost explicit landmark clear")
			}
			var landmarks LandmarkPayload
			if json.Unmarshal(out.Components[Landmarks].Data, &landmarks) != nil || out.Components[Landmarks].Source != "user" || landmarks.Candidates == nil || len(landmarks.Candidates) != 0 {
				t.Fatal("ordinary metadata exposes a cleared landmark")
			}
			var text string
			if e := f.pool.QueryRow(f.ctx, `SELECT search_text FROM carlina.asset_analysis_projections WHERE asset_id=$1::uuid AND revision_id=$2::uuid`, f.assets[0], f.revisions[0]).Scan(&text); e != nil {
				t.Fatal(e)
			}
			if text != "" {
				t.Fatalf("cleared landmark remained in stored effective search text: %q", text)
			}
		}
		assertCleared()
		galleryPublish(t, f, "landmark-after-clear", f.assets, map[Component]json.RawMessage{Landmarks: jsonBytes(LandmarkPayload{Status: "ok", Candidates: []Landmark{{Name: "Later landmark", Context: "direct"}}})})
		assertCleared()
	})
}
