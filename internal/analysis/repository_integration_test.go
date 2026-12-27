//go:build integration

package analysis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

type analysisFixture struct {
	url                            string
	pool                           *pgxpool.Pool
	repo                           *Repository
	ctx                            context.Context
	fx                             testsupport.Schema54Fixture
	actor                          Actor
	access                         IssuedAccess
	assets, revisions, derivatives []string
}

func newAnalysisFixture(t *testing.T, n int) *analysisFixture {
	t.Helper()
	url := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)
	pool, e := database.Open(ctx, url, database.PoolSettings{MaxConnections: 12, ConnectTimeout: 5 * time.Second})
	if e != nil {
		t.Fatal("open analysis database")
	}
	t.Cleanup(pool.Close)
	suffix := fmt.Sprintf("analysis-%x", time.Now().UnixNano())
	fx, e := testsupport.NewSchema54Fixture(ctx, pool, suffix)
	if e != nil {
		t.Fatal(e)
	}
	policies, e := derivativepolicy.NewRepository(pool)
	if e != nil {
		t.Fatal(e)
	}
	_, e = policies.Activate(ctx, derivativepolicy.Actor{UserID: fx.Actor.UserID, SessionID: fx.Actor.SessionID, CSRFHash: fx.Actor.CSRFHash, RequestID: "analysis-fixture"}, derivativepolicy.ActivationInput{LibraryID: fx.LibraryID, ExpectedGeneration: 1, Selection: derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended}, IdempotencyKey: "analysis-fixture"})
	if e != nil {
		t.Fatal(e)
	}
	repo, e := NewRepository(pool)
	if e != nil {
		t.Fatal(e)
	}
	f := &analysisFixture{url: url, pool: pool, repo: repo, ctx: ctx, fx: fx}
	for i := 0; i < n; i++ {
		f.addAsset(t, suffix, i)
	}
	f.access, e = repo.IssueAccess(ctx, fx.Actor.UserID, AccessSpec{LibraryID: fx.LibraryID, Destination: "synthetic test executor", Recipe: "catalogue", ApproveExternal: true, AllowManaged: true})
	if e != nil {
		t.Fatal(e)
	}
	f.actor, e = ActorForToken(f.access.Token)
	if e != nil {
		t.Fatal(e)
	}
	return f
}
func (f *analysisFixture) addAsset(t *testing.T, suffix string, index int) {
	f.addAssetNamed(t, suffix, index, "private-test-name.jpg")
}
func (f *analysisFixture) addAssetNamed(t *testing.T, suffix string, index int, sourceName string) {
	t.Helper()
	tx, e := f.pool.Begin(f.ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback(f.ctx) //nolint:errcheck
	var original, asset, revision, inspection, job, blob, derivative string
	key := fmt.Sprintf("analysis/%s/%d", suffix, index)
	e = tx.QueryRow(f.ctx, `INSERT INTO carlina.blobs(library_id,store_id,purpose,object_key,sha256,byte_length,media_type) VALUES($1::uuid,$2::uuid,'original',$3,lpad(md5($3),64,'0'),128,'image/jpeg') RETURNING blob_id::text`, f.fx.LibraryID, f.fx.OriginalStoreID, key).Scan(&original)
	if e != nil {
		t.Fatal(e)
	}
	e = tx.QueryRow(f.ctx, `INSERT INTO carlina.assets(library_id) VALUES($1::uuid) RETURNING asset_id::text`, f.fx.LibraryID).Scan(&asset)
	if e != nil {
		t.Fatal(e)
	}
	e = tx.QueryRow(f.ctx, `INSERT INTO carlina.jobs(queue,kind,state,result,finished_at) VALUES('media','media.inspect','succeeded','{}',clock_timestamp()) RETURNING job_id::text`).Scan(&inspection)
	if e != nil {
		t.Fatal(e)
	}
	e = tx.QueryRow(f.ctx, `INSERT INTO carlina.asset_revisions(asset_id,library_id,blob_id,revision_number,source_filename,media_type,byte_length,sha256,state,width,height,source_width,source_height,orientation,inspection_version,inspected_at,inspection_job_id) VALUES($1::uuid,$2::uuid,$3::uuid,1,$5,'image/jpeg',128,lpad(md5($1::text),64,'0'),'ready',32,24,32,24,1,'analysis-test-v1',clock_timestamp(),$4::uuid) RETURNING revision_id::text`, asset, f.fx.LibraryID, original, inspection, sourceName).Scan(&revision)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = tx.Exec(f.ctx, `UPDATE carlina.assets SET current_revision_id=$2::uuid WHERE asset_id=$1::uuid`, asset, revision); e != nil {
		t.Fatal(e)
	}
	e = tx.QueryRow(f.ctx, `INSERT INTO carlina.jobs(queue,kind,state,result,finished_at) VALUES('media','media.derivative','succeeded','{}',clock_timestamp()) RETURNING job_id::text`).Scan(&job)
	if e != nil {
		t.Fatal(e)
	}
	e = tx.QueryRow(f.ctx, `INSERT INTO carlina.blobs(library_id,store_id,purpose,object_key,sha256,byte_length,media_type) VALUES($1::uuid,$2::uuid,'derivative',$3,lpad(md5($3),64,'1'),128,'image/jpeg') RETURNING blob_id::text`, f.fx.LibraryID, f.fx.DerivativeStoreID, key+".jpg").Scan(&blob)
	if e != nil {
		t.Fatal(e)
	}
	e = tx.QueryRow(f.ctx, `INSERT INTO carlina.derivatives(revision_id,asset_id,library_id,variant_id,source_focal_revision,job_id,blob_id,output_width,output_height,encoder,encoder_version,color_profile_sha256,completed_at,derivative_policy_binding_id,derivative_policy_binding_generation)
 SELECT $1::uuid,$2::uuid,$3::uuid,v.variant_id,1,$4::uuid,$5::uuid,32,24,'test','1',repeat('a',64),clock_timestamp(),p.binding_id,p.generation
 FROM carlina.library_derivative_policy_executable_current p JOIN carlina.derivative_variants v ON v.policy_id=p.policy_id JOIN carlina.derivative_recipes r ON r.recipe_id=v.recipe_id JOIN carlina.derivative_formats fmt ON fmt.format_id=v.format_id WHERE p.library_id=$3::uuid AND r.recipe_key='catalogue' AND fmt.format_key='jpeg' RETURNING derivative_id::text`, revision, asset, f.fx.LibraryID, job, blob).Scan(&derivative)
	if e != nil {
		t.Fatal(e)
	}
	if e = tx.Commit(f.ctx); e != nil {
		t.Fatal(e)
	}
	f.assets = append(f.assets, asset)
	f.revisions = append(f.revisions, revision)
	f.derivatives = append(f.derivatives, derivative)
}
func (f *analysisFixture) run(t *testing.T, key string, components ...Component) Run {
	t.Helper()
	v, e := f.repo.CreateRun(f.ctx, f.actor, CreateRunInput{RequestKey: key, AssetIDs: f.assets, Model: "synthetic-v1", Components: components})
	if e != nil {
		t.Fatal(e)
	}
	return v
}
func (f *analysisFixture) claim(t *testing.T, run Run, key string) Batch {
	t.Helper()
	b, e := f.repo.Claim(f.ctx, f.actor, ClaimInput{RunID: run.ID, RequestKey: key, WorkerID: "synthetic-worker"})
	if e != nil {
		t.Fatal(e)
	}
	if len(b.Items) == 0 {
		t.Fatalf("claim empty: %s", b.Reason)
	}
	return b
}
func submissionFor(b Batch, key, caption string) SubmitInput {
	items := []ItemSubmission{}
	for _, i := range b.Items {
		items = append(items, ItemSubmission{ItemID: i.ID, LeaseToken: i.LeaseToken, InputSHA256: i.InputSHA256, Components: map[Component]json.RawMessage{Caption: jsonBytes(CaptionPayload{Status: "ok", Text: caption})}})
	}
	return SubmitInput{RunID: b.RunID, BatchID: b.ID, BatchToken: b.Token, RequestKey: key, Items: items}
}
func (f *analysisFixture) human() HumanActor {
	return HumanActor{UserID: f.fx.Actor.UserID, SessionID: f.fx.Actor.SessionID, CSRFHash: f.fx.Actor.CSRFHash, RequestID: "analysis-human-test"}
}
func TestAnalysisCreationClaimAndSubmissionReceipts(t *testing.T) {
	f := newAnalysisFixture(t, 3)
	run := f.run(t, "create", Caption, OCR)
	replay := f.run(t, "create", Caption, OCR)
	if replay.ID != run.ID {
		t.Fatal("creation replay changed run")
	}
	_, e := f.repo.CreateRun(f.ctx, f.actor, CreateRunInput{RequestKey: "create", AssetIDs: f.assets, Model: "changed", Components: []Component{Caption, OCR}})
	if !errors.Is(e, ErrConflict) {
		t.Fatalf("changed create = %v", e)
	}
	b := f.claim(t, run, "claim")
	again, e := f.repo.Claim(f.ctx, f.actor, ClaimInput{RunID: run.ID, RequestKey: "claim", WorkerID: "synthetic-worker"})
	if e != nil || !again.Replay || again.ID != b.ID || string(jsonBytes(again.Items)) != string(jsonBytes(b.Items)) {
		t.Fatalf("claim receipt changed: %v", e)
	}
	_, e = f.repo.Claim(f.ctx, f.actor, ClaimInput{RunID: run.ID, RequestKey: "claim", WorkerID: "other-worker"})
	if !errors.Is(e, ErrConflict) {
		t.Fatalf("changed claim = %v", e)
	}
	input := submissionFor(b, "submit", "needlecaption")
	for i := range input.Items {
		input.Items[i].Components[OCR] = json.RawMessage(`{"status":"ok","text":"raw secret invalid provider","assessment":"wrong"}`)
	}
	accepted, e := f.repo.Submit(f.ctx, f.actor, input)
	if e != nil {
		t.Fatal(e)
	}
	againSubmit, e := f.repo.Submit(f.ctx, f.actor, input)
	if e != nil || !againSubmit.Replay || againSubmit.ID != accepted.ID {
		t.Fatalf("submit receipt replay = %v", e)
	}
	input.Items[0].Components[Caption] = jsonBytes(CaptionPayload{Status: "ok", Text: "changed"})
	if _, e = f.repo.Submit(f.ctx, f.actor, input); !errors.Is(e, ErrConflict) {
		t.Fatalf("changed submit = %v", e)
	}
	page, e := f.repo.Results(f.ctx, f.actor, ResultsInput{RunID: run.ID})
	if e != nil || len(page.Items) != 3 {
		t.Fatalf("results count=%d err=%v", len(page.Items), e)
	}
	for _, item := range page.Items {
		if item.Components[Caption].Status != "ok" || item.Components[OCR].Code != "invalid_component" {
			t.Fatal("component-local failure lost valid caption")
		}
	}
	var raw string
	if e = f.pool.QueryRow(f.ctx, `SELECT jsonb_agg(result)::text FROM carlina.analysis_component_results WHERE run_id=$1::uuid`, run.ID).Scan(&raw); e != nil {
		t.Fatal(e)
	}
	if strings.Contains(raw, "raw secret") || strings.Contains(string(jsonBytes(b)), "private-test-name") {
		t.Fatal("private/invalid material escaped")
	}
	got, e := f.repo.GetRun(f.ctx, f.actor, run.ID)
	if e != nil || got.State != "completed_with_failures" || got.Counts.Partial != 3 {
		t.Fatalf("partial counts=%+v err=%v", got.Counts, e)
	}
}
func TestAnalysisConcurrentClaimLeaseRecoveryAndCancellation(t *testing.T) {
	f := newAnalysisFixture(t, 5)
	run := f.run(t, "leases", Caption)
	var wg sync.WaitGroup
	results := make(chan Batch, 2)
	errs := make(chan error, 2)
	for n := 0; n < 2; n++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b, e := f.repo.Claim(f.ctx, f.actor, ClaimInput{RunID: run.ID, RequestKey: "same-key", WorkerID: "same-worker"})
			results <- b
			errs <- e
		}()
	}
	wg.Wait()
	close(results)
	close(errs)
	for e := range errs {
		if e != nil {
			t.Fatal(e)
		}
	}
	var first Batch
	for b := range results {
		if first.ID == "" {
			first = b
		} else if first.ID != b.ID {
			t.Fatal("concurrent same key claimed different work")
		}
	}
	held, e := f.repo.Claim(f.ctx, f.actor, ClaimInput{RunID: run.ID, RequestKey: "later", WorkerID: "same-worker"})
	if e != nil || held.Reason != "held" {
		t.Fatalf("inflight cap reason=%s err=%v", held.Reason, e)
	}
	renew, e := f.repo.Renew(f.ctx, f.actor, BatchInput{RunID: run.ID, BatchID: first.ID, BatchToken: first.Token})
	if e != nil || !renew.LeaseValid {
		t.Fatalf("renew=%v", e)
	}
	if _, e = f.repo.Release(f.ctx, f.actor, BatchInput{RunID: run.ID, BatchID: first.ID, BatchToken: first.Token}); e != nil {
		t.Fatal(e)
	}
	if _, e = f.repo.Submit(f.ctx, f.actor, submissionFor(first, "stale", "stale")); !errors.Is(e, ErrLeaseLost) {
		t.Fatalf("released publication=%v", e)
	}
	next := f.claim(t, run, "later")
	if next.ID == first.ID {
		t.Fatal("empty/held polling was permanently receipted")
	}
	_, e = f.pool.Exec(f.ctx, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE job_id IN(SELECT job_id FROM carlina.analysis_batch_items WHERE batch_id=$1::uuid)`, next.ID)
	if e != nil {
		t.Fatal(e)
	}
	replay, e := f.repo.Claim(f.ctx, f.actor, ClaimInput{RunID: run.ID, RequestKey: "later", WorkerID: "synthetic-worker"})
	if e != nil || replay.LeaseValid || !replay.Replay {
		t.Fatalf("expired replay=%+v err=%v", replay, e)
	}
	if _, e = f.repo.Renew(f.ctx, f.actor, BatchInput{RunID: run.ID, BatchID: next.ID, BatchToken: next.Token}); !errors.Is(e, ErrLeaseLost) {
		t.Fatalf("expired renewal=%v", e)
	}
	cancelled, e := f.repo.Cancel(f.ctx, f.actor, RunCommand{RunID: run.ID})
	if e != nil || cancelled.Generation != 2 || cancelled.State != "cancelled" {
		t.Fatalf("cancel=%+v err=%v", cancelled, e)
	}
	cancelled, e = f.repo.Cancel(f.ctx, f.actor, RunCommand{RunID: run.ID})
	if e != nil || cancelled.Generation != 2 {
		t.Fatalf("repeat cancel=%v", e)
	}
	if _, e = f.repo.Submit(f.ctx, f.actor, submissionFor(next, "cancelled", "no")); !errors.Is(e, ErrLeaseLost) {
		t.Fatalf("publication after cancellation=%v", e)
	}
}
func TestAnalysisPartialBatchSubmitAndAcceptedReplayAfterCancel(t *testing.T) {
	f := newAnalysisFixture(t, 2)
	run := f.run(t, "partial-batch", Caption)
	batch := f.claim(t, run, "partial-claim")
	input := submissionFor(batch, "first", "first")
	input.Items = input.Items[:1]
	first, e := f.repo.Submit(f.ctx, f.actor, input)
	if e != nil {
		t.Fatal(e)
	}
	second := submissionFor(batch, "second", "second")
	second.Items = second.Items[1:]
	if _, e = f.repo.Submit(f.ctx, f.actor, second); e != nil {
		t.Fatalf("remaining live sibling rejected: %v", e)
	}
	if _, e = f.repo.Cancel(f.ctx, f.actor, RunCommand{RunID: run.ID}); e != nil {
		t.Fatal(e)
	}
	replay, e := f.repo.Submit(f.ctx, f.actor, input)
	if e != nil || !replay.Replay || replay.ID != first.ID {
		t.Fatalf("accepted cancellation replay=%v", e)
	}
}
func TestAnalysisHumanOverridesSearchAndCursorSnapshots(t *testing.T) {
	f := newAnalysisFixture(t, 3)
	run := f.run(t, "search", Caption)
	batch := f.claim(t, run, "search-claim")
	if _, e := f.repo.Submit(f.ctx, f.actor, submissionFor(batch, "search-submit", "olduniqueneedle مشترک")); e != nil {
		t.Fatal(e)
	}
	page, e := f.repo.Search(f.ctx, f.actor, SearchInput{RunID: run.ID, Query: "مشترک", Limit: 1})
	if e != nil || len(page.Hits) != 1 || page.NextCursor == "" {
		t.Fatalf("actual multilingual FTS=%+v err=%v", page, e)
	}
	replacement := "newuniqueneedle مشترک"
	reviewInput := ReviewInput{AssetID: f.assets[0], RevisionID: f.revisions[0], RequestKey: "review", CaptionOverride: &replacement}
	review, e := f.repo.WriteReview(f.ctx, f.human(), reviewInput)
	if e != nil || review.Generation != 1 {
		t.Fatalf("review=%v", e)
	}
	if _, e = f.repo.WriteReview(f.ctx, f.human(), reviewInput); e != nil {
		t.Fatalf("review replay=%v", e)
	}
	if _, e = f.repo.Search(f.ctx, f.actor, SearchInput{RunID: run.ID, Query: "مشترک", Limit: 1, Cursor: page.NextCursor}); !errors.Is(e, ErrConflict) {
		t.Fatalf("changed review cursor=%v", e)
	}
	hits, e := f.repo.Search(f.ctx, f.actor, SearchInput{RunID: run.ID, Query: "newuniqueneedle"})
	if e != nil || len(hits.Hits) != 1 || hits.Hits[0].AssetID != f.assets[0] || strings.Contains(hits.Hits[0].Snippet, "olduniqueneedle") {
		t.Fatalf("effective corrected FTS=%+v err=%v", hits, e)
	}
	rerun := f.run(t, "rerun", Caption)
	b := f.claim(t, rerun, "rerun-claim")
	if _, e = f.repo.Submit(f.ctx, f.actor, submissionFor(b, "rerun-submit", "olduniqueneedle")); e != nil {
		t.Fatal(e)
	}
	hits, e = f.repo.Search(f.ctx, f.actor, SearchInput{RunID: rerun.ID, Query: "newuniqueneedle"})
	if e != nil || len(hits.Hits) != 1 {
		t.Fatalf("human overlay disappeared in rerun=%v", e)
	}
	invalid := reviewInput
	invalid.RequestKey = "stale-cas"
	if _, e = f.repo.WriteReview(f.ctx, f.human(), invalid); !errors.Is(e, ErrConflict) {
		t.Fatalf("stale CAS=%v", e)
	}
	human := f.human()
	human.CSRFHash = strings.Repeat("0", 64)
	if _, e = f.repo.ReadReview(f.ctx, human, ReviewTarget{AssetID: f.assets[0], RevisionID: f.revisions[0]}); !errors.Is(e, ErrAccessDenied) {
		t.Fatalf("forged human CSRF=%v", e)
	}
	other := f.run(t, "other-run", Caption)
	if _, e = f.repo.Search(f.ctx, f.actor, SearchInput{RunID: other.ID, Query: "مشترک", Cursor: page.NextCursor}); !errors.Is(e, ErrConflict) {
		t.Fatalf("cross-run cursor=%v", e)
	}
}
func TestAnalysisGrantAndFrozenAuthorityDrift(t *testing.T) {
	for _, scenario := range []string{"auth", "membership", "focal", "revision", "taxonomy", "policy", "input"} {
		t.Run(scenario, func(t *testing.T) {
			f := newAnalysisFixture(t, 1)
			run := f.run(t, "drift", Caption)
			b := f.claim(t, run, "drift-claim")
			var e error
			switch scenario {
			case "auth":
				_, e = f.pool.Exec(f.ctx, `UPDATE carlina.users SET auth_revision=auth_revision+1 WHERE user_id=$1::uuid`, f.fx.Actor.UserID)
			case "membership":
				_, e = f.pool.Exec(f.ctx, `UPDATE carlina.library_memberships SET role='viewer' WHERE library_id=$1::uuid AND user_id=$2::uuid`, f.fx.LibraryID, f.fx.Actor.UserID)
			case "focal":
				_, e = f.pool.Exec(f.ctx, `UPDATE carlina.assets SET focal_revision=focal_revision+1 WHERE asset_id=$1::uuid`, f.assets[0])
			case "revision":
				_, e = f.pool.Exec(f.ctx, `UPDATE carlina.assets SET current_revision_id=NULL WHERE asset_id=$1::uuid`, f.assets[0])
			case "taxonomy":
				repo, _ := tags.NewRepository(f.pool)
				var node string
				e = f.pool.QueryRow(f.ctx, `SELECT node_id::text FROM carlina.taxonomy_stable_nodes WHERE library_id=$1::uuid AND node_key='scene.night'`, f.fx.LibraryID).Scan(&node)
				if e == nil {
					_, e = repo.ApplyTaxonomy(f.ctx, tags.Actor{UserID: f.fx.Actor.UserID, SessionID: f.fx.Actor.SessionID, CSRFHash: f.fx.Actor.CSRFHash, RequestID: "analysis-taxonomy-drift"}, tags.TaxonomyInput{LibraryID: f.fx.LibraryID, ExpectedGeneration: 1, IdempotencyKey: "analysis-taxonomy-drift", Operation: tags.TaxonomyRename, NodeID: node, Label: "night changed"})
				}
			case "policy":
				repo, _ := derivativepolicy.NewRepository(f.pool)
				_, e = repo.Activate(f.ctx, derivativepolicy.Actor{UserID: f.fx.Actor.UserID, SessionID: f.fx.Actor.SessionID, CSRFHash: f.fx.Actor.CSRFHash, RequestID: "analysis-policy-drift"}, derivativepolicy.ActivationInput{LibraryID: f.fx.LibraryID, ExpectedGeneration: 2, Selection: derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended}, IdempotencyKey: "analysis-policy-drift"})
			case "input":
				_, e = f.pool.Exec(f.ctx, `UPDATE carlina.blobs SET state='orphaned' WHERE blob_id=(SELECT blob_id FROM carlina.derivatives WHERE derivative_id=$1::uuid)`, f.derivatives[0])
			}
			if e != nil {
				t.Fatal(e)
			}
			if _, e = f.repo.AuthorizeInput(f.ctx, f.actor, InputRequest{RunID: run.ID, BatchID: b.ID, ItemID: b.Items[0].ID, LeaseToken: b.Items[0].LeaseToken, InputSHA256: b.Items[0].InputSHA256}); e == nil {
				t.Fatal("stale authority delivered ticket")
			}
			if _, e = f.repo.Submit(f.ctx, f.actor, submissionFor(b, "drift-submit", "no")); e == nil {
				t.Fatal("stale authority published")
			}
		})
	}
}

func (f *analysisFixture) localBinding(t *testing.T, attach bool) string {
	t.Helper()
	tx, e := f.pool.Begin(f.ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback(f.ctx) //nolint:errcheck
	var binding, policy string
	e = tx.QueryRow(f.ctx, `SELECT gen_random_uuid()::text,gen_random_uuid()::text`).Scan(&binding, &policy)
	if e != nil {
		t.Fatal(e)
	}
	_, e = tx.Exec(f.ctx, `INSERT INTO carlina.source_bindings(source_binding_id,library_id,kind,root_reference,local_root_path,root_fingerprint,local_root_directory_fingerprint,state,active_policy_id,selection_generation,created_by,provenance,runtime_available) VALUES($1::uuid,$2::uuid,'local_readonly',$3,'/',repeat('a',64),repeat('b',64),'active',$4::uuid,1,$5::uuid,'analysis-test',TRUE)`, binding, f.fx.LibraryID, "analysis_"+strings.ReplaceAll(binding, "-", ""), policy, f.fx.Actor.UserID)
	if e != nil {
		t.Fatal(e)
	}
	_, e = tx.Exec(f.ctx, `INSERT INTO carlina.source_selection_policies(policy_id,source_binding_id,version,name,default_action,case_mode,definition_digest,created_by) VALUES($1::uuid,$2::uuid,1,'Synthetic all','include','sensitive',repeat('a',64),$3::uuid)`, policy, binding, f.fx.Actor.UserID)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = tx.Exec(f.ctx, `INSERT INTO carlina.source_selection_activations(source_binding_id,previous_policy_id,new_policy_id,generation,activated_by,request_id) VALUES($1::uuid,NULL,$2::uuid,1,$3::uuid,'analysis-source-initial')`, binding, policy, f.fx.Actor.UserID); e != nil {
		t.Fatal(e)
	}
	if attach {
		var scan string
		e = tx.QueryRow(f.ctx, `INSERT INTO carlina.source_scans(source_binding_id,authority_revision,pending_paths,started_by,state,completed_at) VALUES($1::uuid,1,ARRAY[]::text[],$2::uuid,'completed',clock_timestamp()) RETURNING scan_id::text`, binding, f.fx.Actor.UserID).Scan(&scan)
		if e != nil {
			t.Fatal(e)
		}
		for index, asset := range f.assets {
			var object, job string
			e = tx.QueryRow(f.ctx, `INSERT INTO carlina.source_objects(source_binding_id,library_id,external_id,identity_kind,path,name,is_collection,media_type,etag,content_length,seen_scan_id) VALUES($1::uuid,$2::uuid,$3,'local_statx',$4,'private-test-name.jpg',FALSE,'image/jpeg','"analysis-v1"',128,$5::uuid) RETURNING source_object_id::text`, binding, f.fx.LibraryID, "path:"+asset, "/"+asset+"/private-test-name.jpg", scan).Scan(&object)
			if e != nil {
				t.Fatal(e)
			}
			if _, e = tx.Exec(f.ctx, `INSERT INTO carlina.source_assets(source_object_id,source_binding_id,library_id,asset_id) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid)`, object, binding, f.fx.LibraryID, asset); e != nil {
				t.Fatal(e)
			}
			e = tx.QueryRow(f.ctx, `INSERT INTO carlina.jobs(queue,kind,state,result,finished_at) VALUES('source','source.materialize','succeeded','{}',clock_timestamp()) RETURNING job_id::text`).Scan(&job)
			if e != nil {
				t.Fatal(e)
			}
			_, e = tx.Exec(f.ctx, `INSERT INTO carlina.source_materializations(source_object_id,asset_id,library_id,requested_by,materialization_job_id,source_etag,source_byte_length,source_media_type,state,cache_blob_id,revision_id,inspection_job_id,source_binding_id,selection_policy_id,selection_generation,selection_digest,source_name,source_modified_at,completed_at)
    SELECT $1::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid,'"analysis-v1"',128,'image/jpeg','cached',v.blob_id,v.revision_id,v.inspection_job_id,$6::uuid,$7::uuid,1,repeat('a',64),v.source_filename,v.source_modified_at,clock_timestamp() FROM carlina.asset_revisions v WHERE v.revision_id=$8::uuid`, object, asset, f.fx.LibraryID, f.fx.Actor.UserID, job, binding, policy, f.revisions[index])
			if e != nil {
				t.Fatal(e)
			}
		}
	}
	if e = tx.Commit(f.ctx); e != nil {
		t.Fatal(e)
	}
	return binding
}
func (f *analysisFixture) sourceGrant(t *testing.T, binding string) Actor {
	t.Helper()
	a, e := f.repo.IssueAccess(f.ctx, f.fx.Actor.UserID, AccessSpec{LibraryID: f.fx.LibraryID, Destination: "synthetic source executor", ApproveExternal: true, Recipe: "catalogue", SourceBindingIDs: []string{binding}})
	if e != nil {
		t.Fatal(e)
	}
	actor, e := ActorForToken(a.Token)
	if e != nil {
		t.Fatal(e)
	}
	return actor
}
func TestAnalysisSourceApprovalScopeAndRevoke(t *testing.T) {
	f := newAnalysisFixture(t, 1)
	run := f.run(t, "managed-before-attachment", Caption)
	batch := f.claim(t, run, "managed-claim")
	binding := f.localBinding(t, true)
	if _, e := f.repo.Submit(f.ctx, f.actor, submissionFor(batch, "attached", "no")); e == nil {
		t.Fatal("managed grant survived source attachment")
	}
	f.actor = f.sourceGrant(t, binding)
	run = f.run(t, "source-run", Caption)
	batch = f.claim(t, run, "source-claim")
	if _, e := f.pool.Exec(f.ctx, `UPDATE carlina.source_bindings SET authority_revision=authority_revision+1 WHERE source_binding_id=$1::uuid`, binding); e != nil {
		t.Fatal(e)
	}
	if _, e := f.repo.Submit(f.ctx, f.actor, submissionFor(batch, "source-stale", "no")); !errors.Is(e, ErrAccessDenied) {
		t.Fatalf("stale source approval=%v", e)
	}
	// Deletion-only revoke succeeds without the stale binding approval.
	var accessID string
	if e := f.pool.QueryRow(f.ctx, `SELECT access_id::text FROM carlina.analysis_access_grants WHERE token_hash=$1`, f.actor.TokenHash).Scan(&accessID); e != nil {
		t.Fatal(e)
	}
	if _, e := f.repo.RevokeAccess(f.ctx, f.fx.Actor.UserID, accessID); e != nil {
		t.Fatal(e)
	}
	if _, e := f.repo.Context(f.ctx, f.actor); !errors.Is(e, ErrAccessDenied) {
		t.Fatalf("revoked grant context=%v", e)
	}
	if _, e := f.repo.RevokeAccess(f.ctx, f.fx.Actor.UserID, accessID); e != nil {
		t.Fatalf("idempotent revoke=%v", e)
	}
}
func TestAnalysisIndependentGrantsShareSourceWithoutLockUpgrade(t *testing.T) {
	f := newAnalysisFixture(t, 2)
	binding := f.localBinding(t, true)
	first := f.sourceGrant(t, binding)
	second := f.sourceGrant(t, binding)
	input := CreateRunInput{RequestKey: "source-concurrent", AssetIDs: f.assets, Model: "synthetic", Components: []Component{Caption}}
	run1, e := f.repo.CreateRun(f.ctx, first, input)
	if e != nil {
		t.Fatal(e)
	}
	run2, e := f.repo.CreateRun(f.ctx, second, input)
	if e != nil {
		t.Fatal(e)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	start := make(chan struct{})
	for index, actor := range []Actor{first, second} {
		wg.Add(1)
		go func(index int, actor Actor) {
			defer wg.Done()
			<-start
			run := run1
			if index == 1 {
				run = run2
			}
			b, e := f.repo.Claim(f.ctx, actor, ClaimInput{RunID: run.ID, RequestKey: "concurrent-source-claim", WorkerID: fmt.Sprintf("worker-%d", index)})
			if e == nil {
				_, e = f.repo.Submit(f.ctx, actor, submissionFor(b, "concurrent-source-submit", "source"))
			}
			errs <- e
		}(index, actor)
	}
	close(start)
	wg.Wait()
	close(errs)
	for e := range errs {
		if e != nil {
			t.Fatalf("shared source contention=%v", e)
		}
	}
}
func TestAnalysisExplicitDisclosureExpiryAndConnectorOwner(t *testing.T) {
	f := newAnalysisFixture(t, 1)
	for _, spec := range []AccessSpec{{LibraryID: f.fx.LibraryID, Destination: "executor", AllowManaged: true, Recipe: "catalogue"}, {LibraryID: f.fx.LibraryID, ApproveExternal: true, AllowManaged: true, Recipe: "catalogue"}, {LibraryID: f.fx.LibraryID, Destination: "executor", ApproveExternal: true, AllowManaged: true, Recipe: "micro"}} {
		if _, e := f.repo.IssueAccess(f.ctx, f.fx.Actor.UserID, spec); !errors.Is(e, ErrInvalidInput) {
			t.Fatalf("invalid disclosure=%v", e)
		}
	}
	if _, e := f.repo.Context(f.ctx, Actor{TokenHash: f.access.Context.AccessID}); !errors.Is(e, ErrAccessDenied) {
		t.Fatalf("raw access ID was authority=%v", e)
	}
	raw, hash, e := NewToken()
	if e != nil {
		t.Fatal(e)
	}
	_, e = f.pool.Exec(f.ctx, `INSERT INTO carlina.analysis_access_grants(library_id,user_id,auth_revision,token_hash,destination,recipe,allow_managed,approved_sources,approved_external,created_at,expires_at) SELECT library_id,user_id,auth_revision,$2,destination,recipe,allow_managed,approved_sources,TRUE,clock_timestamp()-interval '601 seconds',clock_timestamp()-interval '1 second' FROM carlina.analysis_access_grants WHERE access_id=$1::uuid`, f.access.Context.AccessID, hash)
	if e != nil {
		t.Fatal(e)
	}
	expired, _ := ActorForToken(raw)
	if _, e = f.repo.Context(f.ctx, expired); !errors.Is(e, ErrAccessDenied) {
		t.Fatalf("expired access=%v", e)
	}
	tx, e := f.pool.Begin(f.ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback(f.ctx) //nolint:errcheck
	origin, e := testsupport.EnsureNextcloudOriginPin(f.ctx, tx, "https://analysis.example.test")
	if e != nil {
		t.Fatal(e)
	}
	var other, connector, binding string
	e = tx.QueryRow(f.ctx, `INSERT INTO carlina.users(display_name) VALUES('Synthetic connector owner') RETURNING user_id::text`).Scan(&other)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = tx.Exec(f.ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role) VALUES($1::uuid,$2::uuid,'owner')`, f.fx.LibraryID, other); e != nil {
		t.Fatal(e)
	}
	e = tx.QueryRow(f.ctx, `INSERT INTO carlina.connector_accounts(user_id,provider,server_url,origin_revision_id,external_subject,login_name) VALUES($1::uuid,'nextcloud','https://analysis.example.test',$2::uuid,$1::uuid::text,$1::uuid::text) RETURNING connector_account_id::text`, other, origin).Scan(&connector)
	if e != nil {
		t.Fatal(e)
	}
	e = tx.QueryRow(f.ctx, `INSERT INTO carlina.source_grants(connector_account_id,library_id,root_path) VALUES($1::uuid,$2::uuid,'/Synthetic') RETURNING source_grant_id::text`, connector, f.fx.LibraryID).Scan(&binding)
	if e != nil {
		t.Fatal(e)
	}
	if e = tx.Commit(f.ctx); e != nil {
		t.Fatal(e)
	}
	spec := AccessSpec{LibraryID: f.fx.LibraryID, Destination: "executor", ApproveExternal: true, Recipe: "catalogue", SourceBindingIDs: []string{binding}}
	if _, e = f.repo.IssueAccess(f.ctx, f.fx.Actor.UserID, spec); !errors.Is(e, ErrAccessDenied) {
		t.Fatalf("manager disclosed another connector owner=%v", e)
	}
	issued, e := f.repo.IssueAccess(f.ctx, other, spec)
	if e != nil {
		t.Fatalf("connector owner access=%v", e)
	}
	actor, _ := ActorForToken(issued.Token)
	if _, e = f.pool.Exec(f.ctx, `UPDATE carlina.source_grants SET grant_revision=grant_revision+1 WHERE source_grant_id=$1::uuid`, binding); e != nil {
		t.Fatal(e)
	}
	if _, e = f.repo.Context(f.ctx, actor); !errors.Is(e, ErrAccessDenied) {
		t.Fatalf("stale grant revision=%v", e)
	}
}
func TestAnalysisResultsAndSearchPinPublicationHighwater(t *testing.T) {
	f := newAnalysisFixture(t, 3)
	run := f.run(t, "highwater", Caption)
	batch := f.claim(t, run, "highwater-claim")
	first := submissionFor(batch, "first-publication", "snapshotneedle")
	first.Items = first.Items[:2]
	if _, e := f.repo.Submit(f.ctx, f.actor, first); e != nil {
		t.Fatal(e)
	}
	results, e := f.repo.Results(f.ctx, f.actor, ResultsInput{RunID: run.ID, Limit: 1})
	if e != nil || results.NextCursor == "" {
		t.Fatalf("first result page=%v", e)
	}
	search, e := f.repo.Search(f.ctx, f.actor, SearchInput{RunID: run.ID, Query: "snapshotneedle", Limit: 1})
	if e != nil || search.NextCursor == "" {
		t.Fatalf("first search page=%v", e)
	}
	later := submissionFor(batch, "later-publication", "snapshotneedle")
	later.Items = later.Items[2:]
	if _, e = f.repo.Submit(f.ctx, f.actor, later); e != nil {
		t.Fatal(e)
	}
	next, e := f.repo.Results(f.ctx, f.actor, ResultsInput{RunID: run.ID, Limit: 20, Cursor: results.NextCursor})
	if e != nil || len(next.Items) != 1 {
		t.Fatalf("later publication entered pinned result page count=%d err=%v", len(next.Items), e)
	}
	nextSearch, e := f.repo.Search(f.ctx, f.actor, SearchInput{RunID: run.ID, Query: "snapshotneedle", Cursor: search.NextCursor})
	if e != nil || len(nextSearch.Hits) != 1 {
		t.Fatalf("later publication entered pinned search page count=%d err=%v", len(nextSearch.Hits), e)
	}
	if _, e = f.repo.Search(f.ctx, f.actor, SearchInput{RunID: run.ID, Query: "changed", Cursor: search.NextCursor}); !errors.Is(e, ErrConflict) {
		t.Fatalf("query cursor scope=%v", e)
	}
}
func TestAnalysisSQLImmutabilityAndPublicationFences(t *testing.T) {
	f := newAnalysisFixture(t, 1)
	run := f.run(t, "sql-guards", Caption)
	batch := f.claim(t, run, "sql-claim")
	accepted, e := f.repo.Submit(f.ctx, f.actor, submissionFor(batch, "sql-submit", "safe"))
	if e != nil {
		t.Fatal(e)
	}
	for _, table := range []string{"analysis_access_grants", "analysis_runs", "analysis_run_items", "analysis_batches", "analysis_batch_items", "analysis_submissions", "analysis_component_results"} {
		identity := "run_id"
		id := run.ID
		if table == "analysis_access_grants" {
			identity = "access_id"
			id = f.access.Context.AccessID
		}
		_, e = f.pool.Exec(f.ctx, fmt.Sprintf(`DELETE FROM carlina.%s WHERE %s=$1::uuid`, table, identity), id)
		if e == nil {
			t.Fatalf("%s history deleted", table)
		}
	}
	_, e = f.pool.Exec(f.ctx, `INSERT INTO carlina.analysis_batch_items SELECT gen_random_uuid(),run_id,item_id,job_id,lease_token,attempt,lease_expires_at FROM carlina.analysis_batch_items WHERE batch_id=$1::uuid`, batch.ID)
	if e == nil {
		t.Fatal("orphan batch tuple committed")
	}
	_, e = f.pool.Exec(f.ctx, `UPDATE carlina.analysis_run_states SET publication_generation=publication_generation+1 WHERE run_id=$1::uuid`, run.ID)
	if e == nil {
		t.Fatal("publication head advanced without receipt")
	}
	if _, e = f.repo.Cancel(f.ctx, f.actor, RunCommand{RunID: run.ID}); e != nil {
		t.Fatal(e)
	}
	_, e = f.pool.Exec(f.ctx, `INSERT INTO carlina.analysis_component_results SELECT item_id,run_id,batch_id,gen_random_uuid(),component,result,publication_generation FROM carlina.analysis_component_results WHERE submission_id=$1::uuid`, accepted.ID)
	if e == nil {
		t.Fatal("cancelled SQL publication committed")
	}
}

func TestAnalysisExpiredLeaseReclaimNeverRevivesOldTuple(t *testing.T) {
	f := newAnalysisFixture(t, 1)
	run := f.run(t, "reclaim", Caption)
	old := f.claim(t, run, "old-lease")
	if _, e := f.pool.Exec(f.ctx, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE job_id IN(SELECT job_id FROM carlina.analysis_batch_items WHERE batch_id=$1::uuid)`, old.ID); e != nil {
		t.Fatal(e)
	}
	waiting, e := f.repo.Claim(f.ctx, f.actor, ClaimInput{RunID: run.ID, RequestKey: "retryable-empty", WorkerID: "synthetic-worker"})
	if e != nil || waiting.Reason != "waiting" {
		t.Fatalf("reap waiting=%+v err=%v", waiting, e)
	}
	if _, e = f.pool.Exec(f.ctx, `UPDATE carlina.jobs SET available_at=clock_timestamp() WHERE job_id IN(SELECT job_id FROM carlina.analysis_batch_items WHERE batch_id=$1::uuid)`, old.ID); e != nil {
		t.Fatal(e)
	}
	fresh := f.claim(t, run, "retryable-empty")
	if fresh.Items[0].Attempt != 2 || fresh.Items[0].LeaseToken == old.Items[0].LeaseToken {
		t.Fatal("reclaim did not rotate exact attempt lease")
	}
	if _, e = f.repo.Release(f.ctx, f.actor, BatchInput{RunID: run.ID, BatchID: old.ID, BatchToken: old.Token}); !errors.Is(e, ErrLeaseLost) {
		t.Fatalf("old release reached newer lease=%v", e)
	}
	if _, e = f.repo.Submit(f.ctx, f.actor, submissionFor(old, "stale-reclaim", "no")); !errors.Is(e, ErrLeaseLost) {
		t.Fatalf("old submit reached newer lease=%v", e)
	}
	if _, e = f.repo.Submit(f.ctx, f.actor, submissionFor(fresh, "current-reclaim", "yes")); e != nil {
		t.Fatalf("current reclaim failed=%v", e)
	}
}
func TestAnalysisBranchMasksUserTagsAndLiteralOCRRemainDistinct(t *testing.T) {
	f := newAnalysisFixture(t, 1)
	run := f.run(t, "branch", Tags, Caption, OCR, Landmarks)
	manifest, e := f.repo.GetManifest(f.ctx, f.actor, run.ID)
	if e != nil {
		t.Fatal(e)
	}
	var photograph, person, subject, artwork string
	for _, n := range manifest.Nodes {
		switch n.Key {
		case "media.photograph":
			photograph = n.ID
		case "media.artwork":
			artwork = n.ID
		case "subject.person":
			person = n.ID
			subject = n.Ancestors[0]
		}
	}
	if photograph == "" || artwork == "" || person == "" || subject == "" {
		t.Fatal("eligible taxonomy nodes not loaded")
	}
	// Human user-tag selection retains its existing leaf-only contract;
	// automatic assertions deliberately also admit eligible broader concepts.
	if e = f.pool.QueryRow(f.ctx, `SELECT node_id::text FROM carlina.taxonomy_stable_nodes WHERE library_id=$1::uuid AND node_key='media.painting'`, f.fx.LibraryID).Scan(&artwork); e != nil {
		t.Fatal(e)
	}
	blocked := ReviewInput{AssetID: f.assets[0], RevisionID: f.revisions[0], RequestKey: "branch-review", BlockedNodeIDs: []string{subject}, BlockedLandmarkNames: []string{"UniqueLandmark"}}
	if _, e = f.repo.WriteReview(f.ctx, f.human(), blocked); e != nil {
		t.Fatal(e)
	}
	tagsRepo, _ := tags.NewRepository(f.pool)
	tagActor := tags.Actor{UserID: f.fx.Actor.UserID, SessionID: f.fx.Actor.SessionID, CSRFHash: f.fx.Actor.CSRFHash, RequestID: "analysis-user-media"}
	if _, e = tagsRepo.ApplyUserTags(f.ctx, tagActor, tags.UserTagInput{AssetID: f.assets[0], RevisionID: f.revisions[0], ExpectedTaxonomyGeneration: 1, Operation: tags.TagSet, NodeIDs: []string{artwork}, IdempotencyKey: "analysis-user-media"}); e != nil {
		t.Fatal(e)
	}
	publish := func(run Run, key string) {
		t.Helper()
		b := f.claim(t, run, key+"-claim")
		input := submissionFor(b, key+"-submit", "independentcaption")
		for i := range input.Items {
			input.Items[i].Components = map[Component]json.RawMessage{
				Tags: jsonBytes(TagPayload{Status: "ok", Assertions: []TagAssertion{{NodeID: photograph}, {NodeID: person}}}), Caption: jsonBytes(CaptionPayload{Status: "ok", Text: "independentcaption"}), OCR: jsonBytes(OCRPayload{Status: "ok", Assessment: "readable", Text: "UniqueLandmark literal OCR", Languages: []string{"en"}}), Landmarks: jsonBytes(LandmarkPayload{Status: "ok", Candidates: []Landmark{{Name: "UniqueLandmark", Context: "direct"}}})}
		}
		if _, e = f.repo.Submit(f.ctx, f.actor, input); e != nil {
			t.Fatal(e)
		}
	}
	publish(run, "branch")
	for _, target := range []Run{run, f.run(t, "branch-rerun", Tags, Caption, OCR, Landmarks)} {
		if target.ID != run.ID {
			publish(target, "branch-rerun")
		}
		page, e := f.repo.Results(f.ctx, f.actor, ResultsInput{RunID: target.ID})
		if e != nil || len(page.Items) != 1 {
			t.Fatalf("masked results=%v", e)
		}
		var assertions TagPayload
		var places LandmarkPayload
		if json.Unmarshal(page.Items[0].Components[Tags].Data, &assertions) != nil || len(assertions.Assertions) != 0 {
			t.Fatal("branch rejection or human media suppression lost")
		}
		if json.Unmarshal(page.Items[0].Components[Landmarks].Data, &places) != nil || len(places.Candidates) != 0 {
			t.Fatal("landmark rejection lost")
		}
		if len(page.Items[0].UserTags) != 1 || page.Items[0].UserTags[0].NodeID != artwork {
			t.Fatal("human tag not separate")
		}
		hits, e := f.repo.Search(f.ctx, f.actor, SearchInput{RunID: target.ID, Query: "UniqueLandmark"})
		if e != nil || len(hits.Hits) != 1 {
			t.Fatalf("faithful OCR was incorrectly treated as global word ban=%v", e)
		}
	}
}
func TestAnalysisSourceRevocationSerializesWithPublication(t *testing.T) {
	f := newAnalysisFixture(t, 1)
	binding := f.localBinding(t, true)
	f.actor = f.sourceGrant(t, binding)
	run := f.run(t, "source-publication", Caption)
	batch := f.claim(t, run, "source-publication-claim")
	blocker, e := f.pool.Begin(f.ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer blocker.Rollback(f.ctx) //nolint:errcheck
	var blockerPID int
	e = blocker.QueryRow(f.ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = blocker.Exec(f.ctx, `SELECT 1 FROM carlina.source_bindings WHERE source_binding_id=$1::uuid FOR UPDATE`, binding); e != nil {
		t.Fatal(e)
	}
	result := make(chan error, 1)
	go func() {
		_, e := f.repo.Submit(f.ctx, f.actor, submissionFor(batch, "revoked-publication", "not published"))
		result <- e
	}()
	deadline := time.Now().Add(5 * time.Second)
	blocked := false
	for time.Now().Before(deadline) {
		if e = f.pool.QueryRow(f.ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid)))`, blockerPID).Scan(&blocked); e != nil {
			t.Fatal(e)
		}
		if blocked {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !blocked {
		t.Fatal("publication never reached locked source witness")
	}
	if _, e = blocker.Exec(f.ctx, `UPDATE carlina.source_bindings SET state='revoked',authority_revision=authority_revision+1 WHERE source_binding_id=$1::uuid`, binding); e != nil {
		t.Fatal(e)
	}
	if e = blocker.Commit(f.ctx); e != nil {
		t.Fatal(e)
	}
	if e = <-result; !errors.Is(e, ErrAccessDenied) {
		t.Fatalf("source-revoked publication=%v", e)
	}
	var count int
	if e = f.pool.QueryRow(f.ctx, `SELECT count(*) FROM carlina.analysis_component_results WHERE run_id=$1::uuid`, run.ID).Scan(&count); e != nil || count != 0 {
		t.Fatalf("revoked result count=%d err=%v", count, e)
	}
}
func TestAnalysisSourceSelectionDriftAndUserTagCursorInvalidation(t *testing.T) {
	f := newAnalysisFixture(t, 2)
	run := f.run(t, "tag-cursor", Caption)
	batch := f.claim(t, run, "tag-cursor-claim")
	if _, e := f.repo.Submit(f.ctx, f.actor, submissionFor(batch, "tag-cursor-submit", "tagcursorterm")); e != nil {
		t.Fatal(e)
	}
	page, e := f.repo.Search(f.ctx, f.actor, SearchInput{RunID: run.ID, Query: "tagcursorterm", Limit: 1})
	if e != nil || page.NextCursor == "" {
		t.Fatalf("tag cursor page=%v", e)
	}
	var node string
	if e = f.pool.QueryRow(f.ctx, `SELECT node_id::text FROM carlina.taxonomy_stable_nodes WHERE library_id=$1::uuid AND node_key='media.painting'`, f.fx.LibraryID).Scan(&node); e != nil {
		t.Fatal(e)
	}
	repo, _ := tags.NewRepository(f.pool)
	_, e = repo.ApplyUserTags(f.ctx, tags.Actor{UserID: f.fx.Actor.UserID, SessionID: f.fx.Actor.SessionID, CSRFHash: f.fx.Actor.CSRFHash, RequestID: "analysis-tag-cursor"}, tags.UserTagInput{AssetID: f.assets[0], RevisionID: f.revisions[0], ExpectedTaxonomyGeneration: 1, Operation: tags.TagSet, NodeIDs: []string{node}, IdempotencyKey: "analysis-tag-cursor"})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = f.repo.Search(f.ctx, f.actor, SearchInput{RunID: run.ID, Query: "tagcursorterm", Cursor: page.NextCursor}); !errors.Is(e, ErrConflict) {
		t.Fatalf("changed user tag cursor=%v", e)
	}
	binding := f.localBinding(t, false)
	actor := f.sourceGrant(t, binding)
	selectionTx, e := f.pool.Begin(f.ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer selectionTx.Rollback(f.ctx) //nolint:errcheck
	if _, e = selectionTx.Exec(f.ctx, `INSERT INTO carlina.source_selection_activations(source_binding_id,previous_policy_id,new_policy_id,generation,activated_by,request_id) SELECT source_binding_id,active_policy_id,active_policy_id,selection_generation+1,created_by,'analysis-selection-drift' FROM carlina.source_bindings WHERE source_binding_id=$1::uuid`, binding); e != nil {
		t.Fatal(e)
	}
	if _, e = selectionTx.Exec(f.ctx, `UPDATE carlina.source_bindings SET selection_generation=selection_generation+1 WHERE source_binding_id=$1::uuid`, binding); e != nil {
		t.Fatal(e)
	}
	if e = selectionTx.Commit(f.ctx); e != nil {
		t.Fatal(e)
	}
	if _, e = f.repo.Context(f.ctx, actor); !errors.Is(e, ErrAccessDenied) {
		t.Fatalf("selection drift retained approval=%v", e)
	}
}
func TestAnalysisTaxonomyMembershipLockOrder(t *testing.T) {
	f := newAnalysisFixture(t, 1)
	run := f.run(t, "taxonomy-lock-order", Caption)
	batch := f.claim(t, run, "taxonomy-lock-claim")
	// Reproduce ApplyTaxonomy's taxonomy-head→membership order. A passive
	// publisher must wait for the taxonomy head before retaining membership.
	tx, e := f.pool.Begin(f.ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback(f.ctx) //nolint:errcheck
	var pid int
	if e = tx.QueryRow(f.ctx, `SELECT pg_backend_pid()`).Scan(&pid); e != nil {
		t.Fatal(e)
	}
	if _, e = tx.Exec(f.ctx, `SELECT 1 FROM carlina.taxonomy_states WHERE library_id=$1::uuid FOR UPDATE`, f.fx.LibraryID); e != nil {
		t.Fatal(e)
	}
	result := make(chan error, 1)
	go func() {
		_, e := f.repo.Submit(f.ctx, f.actor, submissionFor(batch, "taxonomy-lock-submit", "safe"))
		result <- e
	}()
	blocked := false
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if e = f.pool.QueryRow(f.ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid)))`, pid).Scan(&blocked); e != nil {
			t.Fatal(e)
		}
		if blocked {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !blocked {
		t.Fatal("publisher did not reach taxonomy authority")
	}
	if _, e = tx.Exec(f.ctx, `UPDATE carlina.library_memberships SET role=role WHERE library_id=$1::uuid AND user_id=$2::uuid`, f.fx.LibraryID, f.fx.Actor.UserID); e != nil {
		t.Fatalf("taxonomy→membership lock inversion: %v", e)
	}
	if e = tx.Commit(f.ctx); e != nil {
		t.Fatal(e)
	}
	if e = <-result; e != nil {
		t.Fatalf("publisher lost unchanged authority during taxonomy contention: %v", e)
	}
}
func TestAnalysisUserTagAndPolicyMutationContention(t *testing.T) {
	for _, mutation := range []string{"user-tag", "policy"} {
		t.Run(mutation, func(t *testing.T) {
			f := newAnalysisFixture(t, 1)
			run := f.run(t, "contended", Caption)
			batch := f.claim(t, run, "contended-claim")
			start := make(chan struct{})
			published := make(chan error, 1)
			changed := make(chan error, 1)
			go func() {
				<-start
				_, e := f.repo.Submit(f.ctx, f.actor, submissionFor(batch, "contended-submit", "safe"))
				published <- e
			}()
			go func() {
				<-start
				var e error
				if mutation == "policy" {
					repo, _ := derivativepolicy.NewRepository(f.pool)
					_, e = repo.Activate(f.ctx, derivativepolicy.Actor{UserID: f.fx.Actor.UserID, SessionID: f.fx.Actor.SessionID, CSRFHash: f.fx.Actor.CSRFHash, RequestID: "contended-policy"}, derivativepolicy.ActivationInput{LibraryID: f.fx.LibraryID, ExpectedGeneration: 2, Selection: derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended}, IdempotencyKey: "contended-policy"})
				} else {
					var node string
					e = f.pool.QueryRow(f.ctx, `SELECT node_id::text FROM carlina.taxonomy_stable_nodes WHERE library_id=$1::uuid AND node_key='media.painting'`, f.fx.LibraryID).Scan(&node)
					if e == nil {
						repo, _ := tags.NewRepository(f.pool)
						_, e = repo.ApplyUserTags(f.ctx, tags.Actor{UserID: f.fx.Actor.UserID, SessionID: f.fx.Actor.SessionID, CSRFHash: f.fx.Actor.CSRFHash, RequestID: "contended-tag"}, tags.UserTagInput{AssetID: f.assets[0], RevisionID: f.revisions[0], ExpectedTaxonomyGeneration: 1, Operation: tags.TagSet, NodeIDs: []string{node}, IdempotencyKey: "contended-tag"})
					}
				}
				changed <- e
			}()
			close(start)
			if e := <-changed; e != nil {
				t.Fatalf("%s mutation contention=%v", mutation, e)
			}
			e := <-published
			if mutation == "user-tag" && e != nil {
				t.Fatalf("user tag blocked valid publication=%v", e)
			}
			if mutation == "policy" && e != nil && !errors.Is(e, ErrConflict) {
				t.Fatalf("policy publication contention=%v", e)
			}
		})
	}
}
func TestAnalysisClaimByteBudgetPreservesUnadmittedAttempt(t *testing.T) {
	f := newAnalysisFixture(t, 3)
	// Choose synthetic artifact byte facts before freezing the run. Geometry
	// remains the fixture's actual 32x24 fact; no recipe bounds substitute for it.
	if _, e := f.pool.Exec(f.ctx, `UPDATE carlina.blobs SET byte_length=$2 WHERE blob_id IN(SELECT blob_id FROM carlina.derivatives WHERE derivative_id=ANY($1::uuid[]))`, f.derivatives, int64(3<<20)); e != nil {
		t.Fatal(e)
	}
	context, e := f.repo.Context(f.ctx, f.actor)
	if e != nil || context.MaxBatchBytes != MaxBatchBytes || context.MaxBatchPixels != MaxBatchPixels {
		t.Fatalf("context batch caps=%+v err=%v", context, e)
	}
	run, e := f.repo.CreateRun(f.ctx, f.actor, CreateRunInput{RequestKey: "byte-budget", AssetIDs: f.assets, Model: "synthetic-v1", Components: []Component{Caption}, BatchSize: 3})
	if e != nil {
		t.Fatal(e)
	}
	request := ClaimInput{RunID: run.ID, RequestKey: "byte-budget-claim", WorkerID: "budget-worker", Limit: 3}
	batch, e := f.repo.Claim(f.ctx, f.actor, request)
	if e != nil || len(batch.Items) != 2 || batch.Reason != "batch_budget" {
		t.Fatalf("budget admission count=%d reason=%s err=%v", len(batch.Items), batch.Reason, e)
	}
	var queued, unattempted int
	var untouchedItem string
	e = f.pool.QueryRow(f.ctx, `SELECT count(*),count(*) FILTER(WHERE j.attempt_count=0 AND NOT EXISTS(SELECT 1 FROM carlina.job_attempts a WHERE a.job_id=j.job_id)),min(i.item_id::text) FROM carlina.analysis_run_items i JOIN carlina.jobs j ON j.job_id=i.job_id WHERE i.run_id=$1::uuid AND j.state='queued'`, run.ID).Scan(&queued, &unattempted, &untouchedItem)
	if e != nil || queued != 1 || unattempted != 1 {
		t.Fatalf("unadmitted candidate queued=%d unattempted=%d err=%v", queued, unattempted, e)
	}
	if _, e = f.repo.Submit(f.ctx, f.actor, submissionFor(batch, "byte-budget-submit", "accepted")); e != nil {
		t.Fatal(e)
	}
	replay, e := f.repo.Claim(f.ctx, f.actor, request)
	if e != nil || !replay.Replay || replay.ID != batch.ID || replay.Reason != "batch_budget" {
		t.Fatalf("immutable budget receipt replay=%+v err=%v", replay, e)
	}
	later, e := f.repo.Claim(f.ctx, f.actor, ClaimInput{RunID: run.ID, RequestKey: "byte-budget-later", WorkerID: "budget-worker", Limit: 3})
	if e != nil || len(later.Items) != 1 || later.Items[0].ID != untouchedItem || later.Items[0].Attempt != 1 {
		t.Fatalf("later unadmitted work=%+v err=%v", later, e)
	}
}
func TestAnalysisLiveReleaseImmediatelyReclaimsWithoutExpiry(t *testing.T) {
	f := newAnalysisFixture(t, 1)
	run := f.run(t, "live-release", Caption)
	first := f.claim(t, run, "live-release-first")
	released, e := f.repo.Release(f.ctx, f.actor, BatchInput{RunID: run.ID, BatchID: first.ID, BatchToken: first.Token})
	if e != nil || released.LeaseValid || released.Reason != "released" {
		t.Fatalf("live release=%+v err=%v", released, e)
	}
	var queued, immediate, originalLeaseStillLive, attemptFinished bool
	var attempts, failures int
	e = f.pool.QueryRow(f.ctx, `SELECT j.state='queued',j.available_at<=clock_timestamp(),bi.lease_expires_at>clock_timestamp(),j.attempt_count,j.failure_count,a.status='retryable' AND a.finished_at IS NOT NULL
 FROM carlina.analysis_batch_items bi JOIN carlina.jobs j ON j.job_id=bi.job_id JOIN carlina.job_attempts a ON a.job_id=bi.job_id AND a.attempt_number=bi.attempt AND a.lease_token=bi.lease_token
 WHERE bi.batch_id=$1::uuid AND bi.item_id=$2::uuid`, first.ID, first.Items[0].ID).Scan(&queued, &immediate, &originalLeaseStillLive, &attempts, &failures, &attemptFinished)
	if e != nil || !queued || !immediate || !originalLeaseStillLive || !attemptFinished || attempts != 1 || failures != 0 {
		t.Fatalf("neutral immediate handoff queued=%v immediate=%v original_live=%v attempt_finished=%v attempts=%d failures=%d err=%v", queued, immediate, originalLeaseStillLive, attemptFinished, attempts, failures, e)
	}
	next := f.claim(t, run, "live-release-next")
	if len(next.Items) != 1 || next.Items[0].ID != first.Items[0].ID || next.Items[0].Attempt != 2 || next.Items[0].LeaseToken == first.Items[0].LeaseToken {
		t.Fatalf("immediate reclaimed tuple=%+v", next.Items)
	}
	if _, e = f.repo.Submit(f.ctx, f.actor, submissionFor(next, "live-release-submit", "reclaimed")); e != nil {
		t.Fatalf("immediate reclaimed publication=%v", e)
	}
}

// nextcloudBinding constructs only synthetic, database-owned source witnesses.
// The credential envelope is inert test data and is never decrypted or sent.
func (f *analysisFixture) nextcloudBinding(t *testing.T) (binding, connector, credential, keyID string) {
	t.Helper()
	tx, e := f.pool.Begin(f.ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback(f.ctx) //nolint:errcheck
	if _, e = tx.Exec(f.ctx, `UPDATE carlina.installation SET credential_active_key_id='analysis-test-key',credential_key_generation=1 WHERE singleton AND credential_key_generation=0 AND credential_active_key_id IS NULL`); e != nil {
		t.Fatal(e)
	}
	if e = tx.QueryRow(f.ctx, `SELECT credential_active_key_id FROM carlina.installation WHERE singleton AND credential_key_generation>0`).Scan(&keyID); e != nil {
		t.Fatal(e)
	}
	origin, e := testsupport.EnsureNextcloudOriginPin(f.ctx, tx, "https://analysis-source.example.test")
	if e != nil {
		t.Fatal(e)
	}
	if e = tx.QueryRow(f.ctx, `INSERT INTO carlina.connector_accounts(user_id,provider,server_url,origin_revision_id,external_subject,login_name) VALUES($1::uuid,'nextcloud','https://analysis-source.example.test',$2::uuid,$1::uuid::text,$1::uuid::text) RETURNING connector_account_id::text`, f.fx.Actor.UserID, origin).Scan(&connector); e != nil {
		t.Fatal(e)
	}
	if e = tx.QueryRow(f.ctx, `INSERT INTO carlina.connector_credentials(connector_account_id,secret_kind,key_id,nonce,ciphertext,envelope_version) VALUES($1::uuid,'app_password',$2,repeat('n',12)::bytea,repeat('c',17)::bytea,1) RETURNING credential_id::text`, connector, keyID).Scan(&credential); e != nil {
		t.Fatal(e)
	}
	if e = tx.QueryRow(f.ctx, `INSERT INTO carlina.source_grants(connector_account_id,library_id,root_path) VALUES($1::uuid,$2::uuid,'/Synthetic') RETURNING source_grant_id::text`, connector, f.fx.LibraryID).Scan(&binding); e != nil {
		t.Fatal(e)
	}
	var scan string
	if e = tx.QueryRow(f.ctx, `INSERT INTO carlina.source_scans(source_grant_id,grant_revision,source_binding_id,authority_revision,pending_paths,started_by,state,completed_at) VALUES($1::uuid,1,$1::uuid,1,ARRAY[]::text[],$2::uuid,'completed',clock_timestamp()) RETURNING scan_id::text`, binding, f.fx.Actor.UserID).Scan(&scan); e != nil {
		t.Fatal(e)
	}
	for index, asset := range f.assets {
		var object, job string
		if e = tx.QueryRow(f.ctx, `INSERT INTO carlina.source_objects(source_grant_id,source_binding_id,connector_account_id,library_id,external_id,identity_kind,path,name,is_collection,media_type,etag,content_length,seen_scan_id) VALUES($1::uuid,$1::uuid,$2::uuid,$3::uuid,$4,'fileid',$5,'private-test-name.jpg',FALSE,'image/jpeg','"analysis-v1"',128,$6::uuid) RETURNING source_object_id::text`, binding, connector, f.fx.LibraryID, "fileid:"+asset, "/Synthetic/"+asset+"/private-test-name.jpg", scan).Scan(&object); e != nil {
			t.Fatal(e)
		}
		if _, e = tx.Exec(f.ctx, `INSERT INTO carlina.source_assets(source_object_id,source_grant_id,source_binding_id,connector_account_id,library_id,asset_id) VALUES($1::uuid,$2::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid)`, object, binding, connector, f.fx.LibraryID, asset); e != nil {
			t.Fatal(e)
		}
		if e = tx.QueryRow(f.ctx, `INSERT INTO carlina.jobs(queue,kind,state,result,finished_at) VALUES('source','source.materialize','succeeded','{}',clock_timestamp()) RETURNING job_id::text`).Scan(&job); e != nil {
			t.Fatal(e)
		}
		if _, e = tx.Exec(f.ctx, `INSERT INTO carlina.source_materializations(source_object_id,asset_id,library_id,requested_by,materialization_job_id,source_etag,source_byte_length,source_media_type,state,cache_blob_id,revision_id,inspection_job_id,source_binding_id,selection_policy_id,selection_generation,selection_digest,source_name,source_modified_at,completed_at)
   SELECT $1::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid,'"analysis-v1"',128,'image/jpeg','cached',v.blob_id,v.revision_id,v.inspection_job_id,b.source_binding_id,b.active_policy_id,b.selection_generation,p.definition_digest,v.source_filename,v.source_modified_at,clock_timestamp() FROM carlina.asset_revisions v JOIN carlina.source_bindings b ON b.source_binding_id=$6::uuid JOIN carlina.source_selection_policies p ON p.policy_id=b.active_policy_id WHERE v.revision_id=$7::uuid`, object, asset, f.fx.LibraryID, f.fx.Actor.UserID, job, binding, f.revisions[index]); e != nil {
			t.Fatal(e)
		}
	}
	if e = tx.Commit(f.ctx); e != nil {
		t.Fatal(e)
	}
	return binding, connector, credential, keyID
}
func TestAnalysisNextcloudCredentialRotationAndGrantFences(t *testing.T) {
	f := newAnalysisFixture(t, 1)
	binding, connector, credential, keyID := f.nextcloudBinding(t)
	f.actor = f.sourceGrant(t, binding)
	run := f.run(t, "nextcloud-fences", Caption)
	batch := f.claim(t, run, "nextcloud-claim")
	input := InputRequest{RunID: run.ID, BatchID: batch.ID, ItemID: batch.Items[0].ID, LeaseToken: batch.Items[0].LeaseToken, InputSHA256: batch.Items[0].InputSHA256}
	if _, e := f.repo.AuthorizeInput(f.ctx, f.actor, input); e != nil {
		t.Fatalf("initial Nextcloud source authority=%v", e)
	}
	rotation, e := f.pool.Begin(f.ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer rotation.Rollback(f.ctx) //nolint:errcheck
	var pid int
	if e = rotation.QueryRow(f.ctx, `SELECT pg_backend_pid()`).Scan(&pid); e != nil {
		t.Fatal(e)
	}
	if _, e = rotation.Exec(f.ctx, `SELECT 1 FROM carlina.connector_credentials WHERE credential_id=$1::uuid FOR UPDATE`, credential); e != nil {
		t.Fatal(e)
	}
	raced := make(chan error, 1)
	go func() { _, e := f.repo.AuthorizeInput(f.ctx, f.actor, input); raced <- e }()
	blocked := false
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if e = f.pool.QueryRow(f.ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid)))`, pid).Scan(&blocked); e != nil {
			t.Fatal(e)
		}
		if blocked {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !blocked {
		t.Fatal("input authorization never reached rotating credential witness")
	}
	if _, e = rotation.Exec(f.ctx, `UPDATE carlina.connector_credentials SET state='superseded',revoked_at=clock_timestamp() WHERE credential_id=$1::uuid`, credential); e != nil {
		t.Fatal(e)
	}
	if _, e = rotation.Exec(f.ctx, `INSERT INTO carlina.connector_credentials(connector_account_id,secret_kind,key_id,nonce,ciphertext,envelope_version) VALUES($1::uuid,'app_password',$2,repeat('m',12)::bytea,repeat('d',17)::bytea,1)`, connector, keyID); e != nil {
		t.Fatal(e)
	}
	if e = rotation.Commit(f.ctx); e != nil {
		t.Fatal(e)
	}
	if e = <-raced; !errors.Is(e, ErrAccessDenied) {
		t.Fatalf("in-flight old credential witness was not fenced=%v", e)
	}
	if _, e = f.repo.AuthorizeInput(f.ctx, f.actor, input); e != nil {
		t.Fatalf("fresh current replacement credential rejected=%v", e)
	}
	if _, e = f.pool.Exec(f.ctx, `UPDATE carlina.source_grants SET grant_revision=grant_revision+1 WHERE source_grant_id=$1::uuid`, binding); e != nil {
		t.Fatal(e)
	}
	if _, e = f.repo.Submit(f.ctx, f.actor, submissionFor(batch, "nextcloud-stale-grant", "no")); !errors.Is(e, ErrAccessDenied) {
		t.Fatalf("changed Nextcloud grant published=%v", e)
	}
}
