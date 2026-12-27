//go:build integration

package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mediaruntime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// Encoded bytes are synthetic; publication and leases, activation, physical
// storage, claims and PostgreSQL locking are real.
func TestOrdinaryDerivativeReclamationPostgreSQL(t *testing.T) {
	url := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, url, database.PoolSettings{MaxConnections: 12, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	// Current repositories require the complete current schema. Historical
	// runtime migration preservation is tested with explicit historical facts
	// in the dedicated media-runtime migration suite.
	baseline := newDerivativeReclaimFixture(t, ctx, pool)

	for _, scenario := range []string{"visible_reclaims", "revoked_excludes_preview", "revoked_pending_retains"} {
		t.Run("source_authority_"+scenario, func(t *testing.T) {
			source := newDerivativeReclaimSourceFixture(t, ctx, pool)
			f := source.reclaim
			references := source.referenceSnapshot(t)
			p := f.preview(t)
			if p.Candidates != 1 || p.Mode != "obsolete" {
				t.Fatalf("visible source candidate=%+v", p)
			}
			if scenario == "revoked_pending_retains" {
				f.leaveClaim(t)
			}
			if scenario != "visible_reclaims" {
				// Existing synthetic source-authority fixture; no DAV calls,
				// credential reads, live grant or unrelated service mutation.
				mustDerivativeReclaimExec(t, ctx, pool, `UPDATE carlina.source_grants SET state='revoked',revoked_at=clock_timestamp() WHERE source_grant_id=$1::uuid`, source.authority.SourceGrantID)
				p = f.preview(t)
			}
			switch scenario {
			case "visible_reclaims":
				if result := f.execute(t, p); result.Reclaimed != 1 || result.Retained != 0 {
					t.Fatalf("visible source result=%+v", result)
				}
				f.assertBlob(t, f.oldID, "orphaned", false)
			case "revoked_excludes_preview":
				if p.Candidates != 0 || p.Mode != "obsolete" {
					t.Fatalf("withdrawn source preview=%+v", p)
				}
				f.assertBlob(t, f.oldID, "available", true)
			case "revoked_pending_retains":
				if p.Candidates != 1 || p.Mode != "resume" {
					t.Fatalf("withdrawn source pending=%+v", p)
				}
				// Make any physical Delete fail; source withdrawal must take
				// the exact-byte retained path, never a reclamation effect.
				noDelete := &derivativeReclaimFaultStore{ObjectStore: f.store, guard: f.store, failBefore: true}
				service, e := NewDerivativeReclaimer(f.producer.repository, noDelete)
				if e != nil {
					t.Fatal(e)
				}
				result, e := service.Execute(ctx, DerivativeReclaimRequest{LibraryID: f.library, ConfirmDigest: p.Digest})
				if e != nil || result.Retained != 1 || result.Reclaimed != 0 {
					t.Fatalf("withdrawn source resume=%+v error=%v", result, e)
				}
				f.assertBlob(t, f.oldID, "available", true)
				if next := f.preview(t); next.Candidates != 0 || next.Mode != "obsolete" {
					t.Fatalf("withdrawn source intent did not settle=%+v", next)
				}
			}
			f.assertBlob(t, f.currentID, "available", true)
			source.assertInputsRetained(t)
			if after := source.referenceSnapshot(t); after != references {
				t.Fatal("source reclamation/withdrawal changed original/cache reference facts")
			}
		})
	}
	t.Run("preview_delete_history_and_exact_regeneration", func(t *testing.T) {
		f := baseline
		before := f.facts(t, false)
		preview := f.preview(t)
		if preview.State != "preview" || preview.Mode != "obsolete" || preview.Candidates != 1 || preview.LogicalBytes != f.old.Bytes {
			t.Fatalf("preview=%+v", preview)
		}
		f.assertBlob(t, f.oldID, "available", true)
		if after := f.facts(t, false); after != before {
			t.Fatal("preview mutated metadata")
		}
		result := f.execute(t, preview)
		if result.State != "completed" || result.Reclaimed != 1 || result.ReclaimedLogicalBytes != f.old.Bytes || result.AlreadyMissing != 0 {
			t.Fatalf("result=%+v", result)
		}
		f.assertBlob(t, f.oldID, "orphaned", false)
		f.assertBlob(t, f.currentID, "available", true)
		if after := f.facts(t, false); after != before {
			t.Fatal("reclamation changed immutable publication/history facts")
		}
		if next := f.preview(t); next.Candidates != 0 {
			t.Fatalf("idempotent preview=%+v", next)
		}
		f.assertClaimImmutable(t)
		// Normal current-target recovery can republish bytes equal to an orphaned
		// old artifact. It creates a fresh generation and preserves old facts.
		if err := f.store.Delete(ctx, f.current.ObjectKey); err != nil {
			t.Fatal(err)
		}
		mustDerivativeReclaimExec(t, ctx, pool, `UPDATE carlina.blobs SET state='orphaned' WHERE blob_id=$1::uuid`, f.currentID)
		attempt, err := f.producer.scheduleDirect(f.variant)
		if err != nil || !attempt.Created {
			t.Fatalf("new recovery attempt created=%t err=%v", attempt.Created, err)
		}
		job, target := f.producer.claimDirect(t, attempt)
		artifact := f.commit(t, target, "old")
		if artifact.SHA256 != f.old.SHA256 {
			t.Fatal("regeneration fixture changed exact bytes")
		}
		if _, err = f.producer.repository.CompleteDerivative(ctx, job.CurrentLease(), target, artifact); err != nil {
			t.Fatal(err)
		}
		f.assertBlob(t, f.oldID, "available", true)
		var generation int
		if err = pool.QueryRow(ctx, `SELECT generation FROM carlina.derivatives WHERE derivative_id=$1::uuid`, target.DerivativeID).Scan(&generation); err != nil {
			t.Fatal(err)
		}
		if generation <= f.currentGeneration {
			t.Fatal("recovery did not advance generation high water")
		}
	})
	t.Run("claim_snapshot_must_match_immutable_columns", func(t *testing.T) {
		f := newDerivativeReclaimFixture(t, ctx, pool)
		batch, e := f.service.preview(ctx, DerivativeReclaimRequest{LibraryID: f.library, Limit: 16}, derivativeReclaimCursor{Version: 1, Library: f.library, Backend: f.store.BackendKey()})
		if e != nil || len(batch.Items) != 1 {
			t.Fatalf("snapshot fixture candidates=%d error=%v", len(batch.Items), e)
		}
		candidate := batch.Items[0].Candidate
		raw, e := json.Marshal(candidate)
		if e != nil {
			t.Fatal(e)
		}
		insert := func(snapshot []byte) error {
			tx, e := pool.Begin(ctx)
			if e != nil {
				return e
			}
			defer rollback(tx)
			_, e = tx.Exec(ctx, `INSERT INTO carlina.derivative_blob_reclamations(blob_id,library_id,store_id,object_key,sha256,byte_length,media_type,source_derivative_id,replacement_derivative_id,replacement_blob_id,snapshot) VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5,$6,$7,$8::uuid,$9::uuid,$10::uuid,$11::jsonb)`, candidate.BlobID, f.library, candidate.StoreID, candidate.Key, candidate.SHA256, candidate.Bytes, candidate.MediaType, candidate.DerivativeID, candidate.ReplacementDerivativeID, candidate.ReplacementBlobID, snapshot)
			return e
		}
		if e = insert(raw); e != nil {
			t.Fatalf("exact snapshot insert refused: %v", e)
		}
		for field, value := range map[string]any{
			"BlobID": candidate.ReplacementBlobID, "StoreID": candidate.BlobID, "Key": "libraries/private/originals/other",
			"SHA256": strings.Repeat("0", 64), "Bytes": candidate.Bytes + 1, "MediaType": "image/png", "DerivativeID": candidate.ReplacementDerivativeID,
			"ReplacementDerivativeID": candidate.DerivativeID, "ReplacementBlobID": candidate.BlobID, "ReplacementKey": candidate.Key,
			"ReplacementSHA256": candidate.SHA256, "ReplacementBytes": candidate.ReplacementBytes + 1, "ReplacementMediaType": "image/png",
			"FormatKey": "jxl", "Extension": "bin", "ReplacementFormatKey": "jxl", "ReplacementExtension": "bin",
			"Source": map[string]any{"derivative_id": candidate.ReplacementDerivativeID}, "Replacement": map[string]any{"derivative_id": candidate.DerivativeID},
		} {
			var snapshot map[string]any
			if e = json.Unmarshal(raw, &snapshot); e != nil {
				t.Fatal(e)
			}
			snapshot[field] = value
			changed, e := json.Marshal(snapshot)
			if e != nil {
				t.Fatal(e)
			}
			if e = insert(changed); e == nil {
				t.Fatalf("mismatched snapshot field %s was admitted", field)
			}
		}
		for _, malformed := range [][]byte{[]byte(`{}`), []byte(`[]`), []byte(`{"BlobID":null}`), []byte(strings.Replace(string(raw), fmt.Sprintf(`"Bytes":%d`, candidate.Bytes), fmt.Sprintf(`"Bytes":"%d"`, candidate.Bytes), 1))} {
			if e = insert(malformed); e == nil {
				t.Fatal("malformed or wrong-typed snapshot was admitted")
			}
		}
	})
	for _, replacement := range []bool{false, true} {
		t.Run(fmt.Sprintf("noncanonical_namespace_replacement_%t", replacement), func(t *testing.T) {
			f := newDerivativeReclaimFixture(t, ctx, pool)
			batch, e := f.service.preview(ctx, DerivativeReclaimRequest{LibraryID: f.library, Limit: 16}, derivativeReclaimCursor{Version: 1, Library: f.library, Backend: f.store.BackendKey()})
			if e != nil || len(batch.Items) != 1 {
				t.Fatalf("namespace fixture candidates=%d error=%v", len(batch.Items), e)
			}
			captured := batch.Items[0].Candidate
			artifact, blob, body := f.old, f.oldID, "reclamation-synthetic-old"
			if replacement {
				artifact, blob, body = f.current, f.currentID, "reclamation-synthetic-current"
			}
			key, e := storage.OriginalObjectKey(f.library, artifact.SHA256)
			if e != nil {
				t.Fatal(e)
			}
			if replacement {
				key, e = storage.CacheObjectKey(f.library, artifact.SHA256)
				if e != nil {
					t.Fatal(e)
				}
			}
			stage, e := f.store.Stage(ctx, strings.NewReader(body), int64(len(body)))
			if e != nil {
				t.Fatal(e)
			}
			if _, e = f.store.Commit(ctx, stage, key); e != nil {
				t.Fatal(e)
			}
			mustDerivativeReclaimExec(t, ctx, pool, `UPDATE carlina.blobs SET object_key=$2 WHERE blob_id=$1::uuid`, blob, key)
			p := f.preview(t)
			if p.Candidates != 0 {
				t.Fatalf("noncanonical namespace candidate=%+v", p)
			}
			if r := f.execute(t, p); r.Reclaimed != 0 {
				t.Fatalf("noncanonical namespace result=%+v", r)
			}
			f.assertBlob(t, f.oldID, "available", true)
			f.assertBlob(t, f.currentID, "available", true)
			if _, e = f.store.Stat(ctx, key); e != nil {
				t.Fatal("nonordinary namespace bytes changed")
			}
			if !replacement {
				// Simulate durable intent from malformed namespace metadata.
				// Every snapshot field still matches its real DB tuple and the
				// INSERT passes the actual migration guard; no trigger bypass.
				captured.Key = key
				raw, e := json.Marshal(captured)
				if e != nil {
					t.Fatal(e)
				}
				tx, e := pool.Begin(ctx)
				if e != nil {
					t.Fatal(e)
				}
				if _, e = tx.Exec(ctx, `INSERT INTO carlina.derivative_blob_reclamations(blob_id,library_id,store_id,object_key,sha256,byte_length,media_type,source_derivative_id,replacement_derivative_id,replacement_blob_id,snapshot) VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5,$6,$7,$8::uuid,$9::uuid,$10::uuid,$11::jsonb)`, captured.BlobID, f.library, captured.StoreID, captured.Key, captured.SHA256, captured.Bytes, captured.MediaType, captured.DerivativeID, captured.ReplacementDerivativeID, captured.ReplacementBlobID, raw); e != nil {
					rollback(tx)
					t.Fatal(e)
				}
				if _, e = tx.Exec(ctx, `UPDATE carlina.blobs SET state='deleting' WHERE blob_id=$1::uuid`, captured.BlobID); e != nil {
					rollback(tx)
					t.Fatal(e)
				}
				if e = tx.Commit(ctx); e != nil {
					t.Fatal(e)
				}
				pending := f.preview(t)
				if pending.Mode != "resume" || pending.Candidates != 1 {
					t.Fatalf("noncanonical pending=%+v", pending)
				}
				result := f.execute(t, pending)
				if result.Retained != 1 || result.Reclaimed != 0 {
					t.Fatalf("noncanonical resume=%+v", result)
				}
				f.assertBlob(t, f.oldID, "available", true)
			}
		})
	}
	t.Run("stale_digest_cursor_bounds_and_scope", func(t *testing.T) {
		f := newDerivativeReclaimFixture(t, ctx, pool)
		p := f.preview(t)
		for _, request := range []DerivativeReclaimRequest{{LibraryID: f.library, Limit: -1}, {LibraryID: f.library, Limit: 51}, {LibraryID: f.library, Cursor: "invalid"}, {LibraryID: "invalid"}} {
			if _, e := f.service.Preview(ctx, request); !errors.Is(e, ErrDerivativeReclaimInvalidInput) {
				t.Fatalf("invalid preview error=%v", e)
			}
		}
		if _, e := f.service.Execute(ctx, DerivativeReclaimRequest{LibraryID: f.library}); !errors.Is(e, ErrDerivativeReclaimInvalidInput) {
			t.Fatalf("missing consent=%v", e)
		}
		mustDerivativeReclaimExec(t, ctx, pool, `UPDATE carlina.assets SET focal_revision=focal_revision+1 WHERE asset_id=$1::uuid`, f.asset)
		if _, e := f.service.Execute(ctx, DerivativeReclaimRequest{LibraryID: f.library, ConfirmDigest: p.Digest}); !errors.Is(e, ErrDerivativeReclaimPreviewChanged) {
			t.Fatalf("stale digest=%v", e)
		}
		f.assertBlob(t, f.oldID, "available", true)
		cursor := encodeDerivativeReclaimCursor(derivativeReclaimCursor{Version: 1, Library: f.library, Backend: "other", At: time.Now(), Blob: f.oldID})
		if _, e := f.service.Preview(ctx, DerivativeReclaimRequest{LibraryID: f.library, Cursor: cursor}); !errors.Is(e, ErrDerivativeReclaimInvalidInput) {
			t.Fatalf("scope-widening cursor=%v", e)
		}
	})
	for _, scenario := range []string{"missing_old", "conflicting_old", "missing_replacement", "conflicting_replacement", "same_key_other_store", "active_review", "shared_blob", "active_preparation"} {
		t.Run(scenario, func(t *testing.T) {
			f := newDerivativeReclaimFixture(t, ctx, pool)
			switch scenario {
			case "missing_old":
				if err := f.store.Delete(ctx, f.old.ObjectKey); err != nil {
					t.Fatal(err)
				}
			case "conflicting_old":
				f.replacePhysical(t, f.old.ObjectKey, "conflicting")
			case "missing_replacement":
				if err := f.store.Delete(ctx, f.current.ObjectKey); err != nil {
					t.Fatal(err)
				}
			case "conflicting_replacement":
				f.replacePhysical(t, f.current.ObjectKey, "conflicting")
			case "same_key_other_store":
				mustDerivativeReclaimExec(t, ctx, pool, `INSERT INTO carlina.blobs(library_id,store_id,purpose,object_key,sha256,byte_length,media_type) SELECT library_id,original_store_id,'derivative',$2,$3,$4,$5 FROM carlina.libraries WHERE library_id=$1::uuid`, f.library, f.old.ObjectKey, f.old.SHA256, f.old.Bytes, f.old.MediaType)
			case "active_review":
				f.pinReview(t)
			case "shared_blob":
				f.shareOld(t)
			case "active_preparation":
				// Captured current targets become obsolete in a later focal fixture, but
				// remain protected while their finite plan has active intent.
				f.execute(t, f.preview(t))
				f.preparation.start(t)
				f.preparation.schedule(t)
				// Its captured work target has current focal2. Make that old output the
				// candidate and publish focal3 before examining the frozen references.
				f.old, f.oldID, f.oldDerivative = f.current, f.currentID, f.currentDerivative
				f.advanceAndPublish(t, "third")
			}
			p := f.preview(t)
			if scenario == "same_key_other_store" || scenario == "active_review" || scenario == "shared_blob" || scenario == "active_preparation" {
				if p.Candidates != 0 {
					t.Fatalf("protected preview=%+v", p)
				}
				return
			}
			if p.Candidates != 1 {
				t.Fatalf("candidate preview=%+v", p)
			}
			r := f.execute(t, p)
			if scenario == "missing_old" {
				if r.Reclaimed != 1 || r.AlreadyMissing != 1 {
					t.Fatalf("missing result=%+v", r)
				}
				f.assertBlob(t, f.oldID, "orphaned", false)
			} else {
				if r.Retained != 1 || r.Reclaimed != 0 {
					t.Fatalf("retained result=%+v", r)
				}
				expected := "available"
				if scenario == "conflicting_old" {
					expected = "orphaned"
				}
				f.assertBlob(t, f.oldID, expected, true)
			}
		})
	}
	for _, point := range []string{"before_unlink", "after_unlink"} {
		t.Run(point+"_resume", func(t *testing.T) {
			f := newDerivativeReclaimFixture(t, ctx, pool)
			failing := &derivativeReclaimFaultStore{ObjectStore: f.store, guard: f.store, failBefore: point == "before_unlink", failAfter: point == "after_unlink"}
			service, e := NewDerivativeReclaimer(f.producer.repository, failing)
			if e != nil {
				t.Fatal(e)
			}
			p := f.preview(t)
			r, e := service.Execute(ctx, DerivativeReclaimRequest{LibraryID: f.library, ConfirmDigest: p.Digest})
			if !errors.Is(e, ErrDerivativeReclaimUnavailable) || r.State != "partial" {
				t.Fatalf("failure result=%+v error=%v", r, e)
			}
			f.assertBlob(t, f.oldID, "deleting", point == "before_unlink")
			resume := f.preview(t)
			if resume.Mode != "resume" || resume.Candidates != 1 {
				t.Fatalf("resume=%+v", resume)
			}
			done := f.execute(t, resume)
			if done.Reclaimed != 1 || (point == "after_unlink" && done.AlreadyMissing != 1) {
				t.Fatalf("resumed result=%+v", done)
			}
			f.assertBlob(t, f.oldID, "orphaned", false)
		})
	}
	for _, protection := range []string{"review", "replacement_loss", "busy", "focal_change"} {
		t.Run("resume_new_"+protection, func(t *testing.T) {
			f := newDerivativeReclaimFixture(t, ctx, pool)
			f.leaveClaim(t)
			switch protection {
			case "review":
				f.pinReview(t)
			case "replacement_loss":
				if e := f.store.Delete(ctx, f.current.ObjectKey); e != nil {
					t.Fatal(e)
				}
			case "busy":
				// Bump focal to produce an exact, genuinely admitted direct job.
				mustDerivativeReclaimExec(t, ctx, pool, `UPDATE carlina.assets SET focal_revision=focal_revision+1 WHERE asset_id=$1::uuid`, f.asset)
				if _, e := f.producer.scheduleDirect(f.variant); e != nil {
					t.Fatal(e)
				}
			case "focal_change":
				mustDerivativeReclaimExec(t, ctx, pool, `UPDATE carlina.assets SET focal_revision=focal_revision+1 WHERE asset_id=$1::uuid`, f.asset)
			}
			resume := f.preview(t)
			if resume.Mode != "resume" {
				t.Fatalf("pending not prioritized=%+v", resume)
			}
			r := f.execute(t, resume)
			if r.Retained != 1 || r.Reclaimed != 0 {
				t.Fatalf("new protection=%+v", r)
			}
			f.assertBlob(t, f.oldID, "available", true)
		})
	}
	t.Run("jpeg_requires_exact_jpeg_replacement", func(t *testing.T) {
		f := newDerivativeReclaimFixture(t, ctx, pool)
		tx, e := pool.Begin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		variants, e := loadAutomaticV2Variants(ctx, tx, f.producer.scope.PolicyID)
		if e != nil {
			t.Fatal(e)
		}
		if e = tx.Commit(ctx); e != nil {
			t.Fatal(e)
		}
		found := false
		for _, variant := range variants {
			if variant.RecipeKey == f.variant.RecipeKey && variant.FormatKey == "avif" {
				f.variant = variant
				found = true
				break
			}
		}
		if !found {
			t.Fatal("fixture lacks same-recipe AVIF")
		}
		_, _, _, _ = f.publish(t, "current-avif")
		if e = f.store.Delete(ctx, f.current.ObjectKey); e != nil {
			t.Fatal(e)
		}
		mustDerivativeReclaimExec(t, ctx, pool, `UPDATE carlina.blobs SET state='orphaned' WHERE blob_id=$1::uuid`, f.currentID)
		if p := f.preview(t); p.Candidates != 0 {
			t.Fatalf("AVIF was treated as JPEG replacement: %+v", p)
		}
		f.assertBlob(t, f.oldID, "available", true)
	})
	t.Run("binding_obsolete_same_recipe_replacement", func(t *testing.T) {
		f := newDerivativeReclaimFixture(t, ctx, pool)
		f.execute(t, f.preview(t))
		f.old, f.oldID, f.oldDerivative = f.current, f.currentID, f.currentDerivative
		policies, e := derivativepolicy.NewRepository(pool)
		if e != nil {
			t.Fatal(e)
		}
		actor := f.preparation.actor
		if _, e = policies.Activate(ctx, derivativepolicy.Actor{UserID: actor.UserID, SessionID: actor.SessionID, CSRFHash: actor.CSRFHash, RequestID: "reclaim-binding"}, derivativepolicy.ActivationInput{LibraryID: f.library, ExpectedGeneration: 2, Selection: derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended}, IdempotencyKey: "reclaim-binding"}); e != nil {
			t.Fatal(e)
		}
		f.producer.scope, e = loadExecutableDerivativePolicyScope(ctx, pool, f.library)
		if e != nil {
			t.Fatal(e)
		}
		f.current, f.currentID, f.currentDerivative, f.currentGeneration = f.publish(t, "binding-current")
		p := f.preview(t)
		if p.Candidates != 1 {
			t.Fatalf("binding preview=%+v", p)
		}
		if r := f.execute(t, p); r.Reclaimed != 1 {
			t.Fatalf("binding result=%+v", r)
		}
		f.assertBlob(t, f.oldID, "orphaned", false)
		f.assertBlob(t, f.currentID, "available", true)
	})
	t.Run("bounded_keyset_scan_and_cursor", func(t *testing.T) {
		f := newDerivativeReclaimFixture(t, ctx, pool)
		f.execute(t, f.preview(t))
		// Unreferenced catalog derivative rows are inventory only, never
		// inferred safe from their absence of publication metadata.
		mustDerivativeReclaimExec(t, ctx, pool, `INSERT INTO carlina.blobs(library_id,store_id,purpose,object_key,sha256,byte_length,media_type)
         SELECT library_id,derivative_store_id,'derivative','reclaim-inventory/'||n,encode(sha256(convert_to('reclaim-inventory-'||n,'UTF8')),'hex'),1,'image/jpeg'
         FROM carlina.libraries CROSS JOIN generate_series(1,513) n WHERE library_id=$1::uuid`, f.library)
		p := f.preview(t)
		if p.Scanned != 512 || p.Candidates != 0 || p.Exhausted || p.NextCursor == "" {
			t.Fatalf("bounded first page=%+v", p)
		}
		second, e := f.service.Preview(ctx, DerivativeReclaimRequest{LibraryID: f.library, Cursor: p.NextCursor})
		if e != nil || second.Scanned < 1 || second.Scanned > 3 || !second.Exhausted || second.Candidates != 0 {
			t.Fatalf("bounded continuation=%+v error=%v", second, e)
		}
	})
	t.Run("active_direct_and_group_jobs", func(t *testing.T) {
		for _, group := range []bool{false, true} {
			f := newDerivativeReclaimFixture(t, ctx, pool)
			mustDerivativeReclaimExec(t, ctx, pool, `UPDATE carlina.assets SET focal_revision=focal_revision+1 WHERE asset_id=$1::uuid`, f.asset)
			if group {
				f.producer.target = inspectionTargetForRuntimeAcceptance(t, ctx, pool, f.producer.target.RevisionID)
				if _, e := f.producer.scheduleGroup(); e != nil {
					t.Fatal(e)
				}
			} else {
				if _, e := f.producer.scheduleDirect(f.variant); e != nil {
					t.Fatal(e)
				}
			}
			p := f.preview(t)
			if p.State != "busy" {
				t.Fatalf("group=%t preview=%+v", group, p)
			}
			r := f.execute(t, p)
			if r.State != "busy" || r.Reclaimed != 0 {
				t.Fatalf("busy result=%+v", r)
			}
			f.assertBlob(t, f.oldID, "available", true)
		}
	})
	t.Run("synthetic_revision_obsolete_real_publication", func(t *testing.T) {
		f := newDerivativeReclaimFixture(t, ctx, pool)
		f.execute(t, f.preview(t))
		f.old, f.oldID, f.oldDerivative = f.current, f.currentID, f.currentDerivative
		oldRevision := f.producer.target.RevisionID
		var immutableBefore string
		if e := pool.QueryRow(ctx, `SELECT jsonb_build_array(to_jsonb(r),to_jsonb(b))::text FROM carlina.asset_revisions r JOIN carlina.blobs b ON b.blob_id=r.blob_id WHERE r.revision_id=$1::uuid`, oldRevision).Scan(&immutableBefore); e != nil {
			t.Fatal(e)
		}
		f.syntheticNextRevision(t)
		f.current, f.currentID, f.currentDerivative, f.currentGeneration = f.publish(t, "revision-current")
		p := f.preview(t)
		if p.Candidates != 1 {
			t.Fatalf("revision preview=%+v", p)
		}
		if r := f.execute(t, p); r.Reclaimed != 1 {
			t.Fatalf("revision result=%+v", r)
		}
		f.assertBlob(t, f.oldID, "orphaned", false)
		f.assertBlob(t, f.currentID, "available", true)
		var immutableAfter string
		if e := pool.QueryRow(ctx, `SELECT jsonb_build_array(to_jsonb(r),to_jsonb(b))::text FROM carlina.asset_revisions r JOIN carlina.blobs b ON b.blob_id=r.blob_id WHERE r.revision_id=$1::uuid`, oldRevision).Scan(&immutableAfter); e != nil {
			t.Fatal(e)
		}
		if immutableAfter != immutableBefore {
			t.Fatal("revision fixture/reclamation rewrote old revision or original blob facts")
		}
	})
	for _, group := range []bool{false, true} {
		t.Run(fmt.Sprintf("actual_admission_during_effect_group_%t", group), func(t *testing.T) {
			f := newDerivativeReclaimFixture(t, ctx, pool)
			variant := f.missingVariant(t)
			entered, release := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			defer unblock()
			blocking := &derivativeReclaimFaultStore{ObjectStore: f.store, guard: f.store, entered: entered, release: release}
			service, e := NewDerivativeReclaimer(f.producer.repository, blocking)
			if e != nil {
				t.Fatal(e)
			}
			p := f.preview(t)
			effectDone := make(chan error, 1)
			go func() {
				r, e := service.Execute(ctx, DerivativeReclaimRequest{LibraryID: f.library, ConfirmDigest: p.Digest})
				if e == nil && r.Reclaimed != 1 {
					e = fmt.Errorf("effect reclaimed=%d", r.Reclaimed)
				}
				effectDone <- e
			}()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("effect did not pause before unlink")
			}
			admissionPID := make(chan uint32, 1)
			admitted := make(chan error, 1)
			go func() {
				tx, e := pool.Begin(ctx)
				if e != nil {
					admitted <- e
					return
				}
				defer rollback(tx)
				admissionPID <- tx.Conn().PgConn().PID()
				if group {
					result, e := f.producer.repository.scheduleAutomaticDerivativeOperation(ctx, tx, f.producer.target, f.producer.scope, []derivativeVariant{variant})
					if e == nil && !result.Created {
						e = fmt.Errorf("missing grouped variant was not admitted")
					}
					if e != nil {
						admitted <- e
						return
					}
				} else {
					present, e := EnsureDerivativeDependencyTx(ctx, tx, f.producer.jobs, DerivativeDependencyRequest{
						RevisionID: f.producer.target.RevisionID, AssetID: f.asset, LibraryID: f.library, PolicyID: f.producer.scope.PolicyID,
						PolicyBindingID: f.producer.scope.BindingID, PolicyBindingGeneration: f.producer.scope.Generation, PolicyDefinitionDigest: f.producer.scope.DefinitionDigest,
						RecipeKey: variant.RecipeKey, FormatKey: variant.FormatKey})
					if e == nil && !present {
						e = fmt.Errorf("missing direct variant was not admitted")
					}
					if e != nil {
						admitted <- e
						return
					}
				}
				admitted <- tx.Commit(ctx)
			}()
			var pid uint32
			select {
			case pid = <-admissionPID:
			case e := <-admitted:
				t.Fatalf("admission returned before effect release: %v", e)
			case <-time.After(5 * time.Second):
				t.Fatal("admission did not start")
			}
			waitForDerivativeReclaimAdmissionLock(t, ctx, pool, pid, admitted)
			var count int
			if e = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.derivatives WHERE revision_id=$1::uuid AND variant_id=$2::uuid`, f.producer.target.RevisionID, variant.ID).Scan(&count); e != nil {
				t.Fatal(e)
			}
			if count != 0 {
				t.Fatal("admission published a derivative while deletion held library exclusion")
			}
			unblock()
			select {
			case e := <-effectDone:
				if e != nil {
					t.Fatal(e)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("effect failed to finish after release")
			}
			select {
			case e := <-admitted:
				if e != nil {
					t.Fatal(e)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("actual admission did not finish after effect release")
			}
			var kind string
			if e = pool.QueryRow(ctx, `SELECT count(*),min(job.kind) FROM carlina.derivatives derivative LEFT JOIN carlina.derivative_operations operation ON operation.operation_id=derivative.operation_id JOIN carlina.jobs job ON job.job_id=COALESCE(derivative.job_id,operation.job_id) WHERE derivative.revision_id=$1::uuid AND derivative.variant_id=$2::uuid AND job.state='queued'`, f.producer.target.RevisionID, variant.ID).Scan(&count, &kind); e != nil {
				t.Fatal(e)
			}
			wantKind := "media.derivative"
			if group {
				wantKind = "media.derivative_operation"
			}
			if count != 1 || kind != wantKind {
				t.Fatalf("durable admission count=%d kind=%s want=%s", count, kind, wantKind)
			}
			tx, e := pool.Begin(ctx)
			if e != nil {
				t.Fatal(e)
			}
			if group {
				replay, e := f.producer.repository.scheduleAutomaticDerivativeOperation(ctx, tx, f.producer.target, f.producer.scope, []derivativeVariant{variant})
				if e != nil || replay.Created {
					rollback(tx)
					t.Fatalf("group replay created=%t error=%v", replay.Created, e)
				}
			} else {
				present, e := EnsureDerivativeDependencyTx(ctx, tx, f.producer.jobs, DerivativeDependencyRequest{RevisionID: f.producer.target.RevisionID, AssetID: f.asset, LibraryID: f.library, PolicyID: f.producer.scope.PolicyID, PolicyBindingID: f.producer.scope.BindingID, PolicyBindingGeneration: f.producer.scope.Generation, PolicyDefinitionDigest: f.producer.scope.DefinitionDigest, RecipeKey: variant.RecipeKey, FormatKey: variant.FormatKey})
				if e != nil || !present {
					rollback(tx)
					t.Fatalf("direct replay present=%t error=%v", present, e)
				}
			}
			if e = tx.Commit(ctx); e != nil {
				t.Fatal(e)
			}
			if e = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.derivatives WHERE revision_id=$1::uuid AND variant_id=$2::uuid`, f.producer.target.RevisionID, variant.ID).Scan(&count); e != nil {
				t.Fatal(e)
			}
			if count != 1 {
				t.Fatalf("admission replay duplicated derivatives: %d", count)
			}
			f.assertBlob(t, f.oldID, "orphaned", false)
		})
	}
	t.Run("busy_resume_releases_library_before_blob_wait", func(t *testing.T) {
		f := newDerivativeReclaimFixture(t, ctx, pool)
		f.leaveClaim(t)
		variant := f.missingVariant(t)
		if attempt, e := f.producer.scheduleDirect(variant); e != nil || !attempt.Created {
			t.Fatalf("busy publication admission created=%t error=%v", attempt.Created, e)
		}
		holder, e := pool.Begin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		defer rollback(holder)
		holderPID := holder.Conn().PgConn().PID()
		if _, e = holder.Exec(ctx, `SELECT 1 FROM carlina.blobs WHERE blob_id=$1::uuid FOR UPDATE`, f.oldID); e != nil {
			t.Fatal(e)
		}
		// Any Delete is a test failure; busy recovery may only settle truthful
		// cache availability after releasing authority locks.
		noDelete := &derivativeReclaimFaultStore{ObjectStore: f.store, guard: f.store, failBefore: true}
		service, e := NewDerivativeReclaimer(f.producer.repository, noDelete)
		if e != nil {
			t.Fatal(e)
		}
		pending := f.preview(t)
		type execution struct {
			result DerivativeReclaimResult
			err    error
		}
		done := make(chan execution, 1)
		go func() {
			r, e := service.Execute(ctx, DerivativeReclaimRequest{LibraryID: f.library, ConfirmDigest: pending.Digest})
			done <- execution{r, e}
		}()
		waitForDerivativeReclaimBlobWait(t, ctx, pool, holderPID)
		// Use a real admission/reuse producer while the retained helper still
		// waits on the held blob. Its library SHARE must now be obtainable.
		probeCtx, stop := context.WithTimeout(ctx, 2*time.Second)
		probe, e := pool.Begin(probeCtx)
		if e != nil {
			stop()
			t.Fatal(e)
		}
		present, e := EnsureDerivativeDependencyTx(probeCtx, probe, f.producer.jobs, DerivativeDependencyRequest{RevisionID: f.producer.target.RevisionID, AssetID: f.asset, LibraryID: f.library, PolicyID: f.producer.scope.PolicyID, PolicyBindingID: f.producer.scope.BindingID, PolicyBindingGeneration: f.producer.scope.Generation, PolicyDefinitionDigest: f.producer.scope.DefinitionDigest, RecipeKey: variant.RecipeKey, FormatKey: variant.FormatKey})
		if e != nil || !present {
			rollback(probe)
			stop()
			t.Fatalf("library remained held while busy settlement waited on blob: present=%t error=%v", present, e)
		}
		if e = probe.Commit(probeCtx); e != nil {
			stop()
			t.Fatal(e)
		}
		stop()
		select {
		case r := <-done:
			t.Fatalf("busy settlement bypassed held blob: %+v/%v", r.result, r.err)
		default:
		}
		if e = holder.Commit(ctx); e != nil {
			t.Fatal(e)
		}
		select {
		case r := <-done:
			if r.err != nil || r.result.Retained != 1 || r.result.Reclaimed != 0 {
				t.Fatalf("busy retained result=%+v error=%v", r.result, r.err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("busy settlement did not finish after blob release")
		}
		f.assertBlob(t, f.oldID, "available", true)
	})
	t.Run("concurrent_execute", func(t *testing.T) {
		f := newDerivativeReclaimFixture(t, ctx, pool)
		entered, release := make(chan struct{}), make(chan struct{})
		blocking := &derivativeReclaimFaultStore{ObjectStore: f.store, guard: f.store, entered: entered, release: release}
		service, e := NewDerivativeReclaimer(f.producer.repository, blocking)
		if e != nil {
			t.Fatal(e)
		}
		p := f.preview(t)
		type execution struct {
			result DerivativeReclaimResult
			err    error
		}
		first := make(chan execution, 1)
		go func() {
			r, e := service.Execute(ctx, DerivativeReclaimRequest{LibraryID: f.library, ConfirmDigest: p.Digest})
			first <- execution{r, e}
		}()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("effect did not reach physical deletion")
		}
		second := make(chan execution, 1)
		go func() {
			r, e := f.service.Execute(ctx, DerivativeReclaimRequest{LibraryID: f.library, ConfirmDigest: p.Digest})
			second <- execution{r, e}
		}()
		close(release)
		a, b := <-first, <-second
		if a.err != nil || a.result.Reclaimed != 1 || !errors.Is(b.err, ErrDerivativeReclaimPreviewChanged) {
			t.Fatalf("concurrent outcomes first=%+v/%v second=%+v/%v", a.result, a.err, b.result, b.err)
		}
	})
}

type derivativeReclaimFixture struct {
	ctx                                                context.Context
	pool                                               *pgxpool.Pool
	library, asset                                     string
	preparation                                        *finitePreparationFixture
	producer                                           *derivativeAvailableRecoveryFixture
	variant                                            derivativeVariant
	store                                              *storage.LocalStore
	service                                            *DerivativeReclaimer
	old, current                                       DerivativeArtifact
	oldID, currentID, oldDerivative, currentDerivative string
	currentGeneration                                  int
}

func newDerivativeReclaimFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool) *derivativeReclaimFixture {
	t.Helper()
	base := newFinitePreparationFixture(t, ctx, pool, 1, derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended})
	target := inspectionTargetForRuntimeAcceptance(t, ctx, pool, base.assets[0].RevisionID)
	store, e := storage.NewLocalStore(base.backend, t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	scope, e := loadExecutableDerivativePolicyScope(ctx, pool, base.library)
	if e != nil {
		t.Fatal(e)
	}
	tx, e := pool.Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	variants, e := loadAutomaticV2Variants(ctx, tx, scope.PolicyID)
	if e != nil {
		t.Fatal(e)
	}
	if e = tx.Commit(ctx); e != nil {
		t.Fatal(e)
	}
	var variant derivativeVariant
	for _, v := range variants {
		if v.RecipeKey == "catalogue" && v.FormatKey == "jpeg" {
			variant = v
			break
		}
	}
	if variant.ID == "" {
		t.Fatal("fixture lacks exact catalogue JPEG variant")
	}
	variant.ServiceLevel = "immediate_catalogue"
	variant.Priority = 700
	variant.Ordinal = 0
	producer := &derivativeAvailableRecoveryFixture{ctx: ctx, pool: pool, repository: base.repository, jobs: base.jobs, store: store, target: target, scope: scope, plan: []derivativeVariant{variant}}
	service, e := NewDerivativeReclaimer(base.repository, store)
	if e != nil {
		t.Fatal(e)
	}
	f := &derivativeReclaimFixture{ctx: ctx, pool: pool, library: base.library, asset: target.AssetID, preparation: base, producer: producer, variant: variant, store: store, service: service}
	f.old, f.oldID, f.oldDerivative, _ = f.publish(t, "old")
	f.advanceAndPublish(t, "current")
	return f
}

func (f *derivativeReclaimFixture) publish(t *testing.T, body string) (DerivativeArtifact, string, string, int) {
	t.Helper()
	attempt, e := f.producer.scheduleDirect(f.variant)
	if e != nil || !attempt.Created {
		t.Fatalf("schedule direct created=%t error=%v", attempt.Created, e)
	}
	job, target := f.producer.claimDirect(t, attempt)
	artifact := f.commit(t, target, body)
	if _, e = f.producer.repository.CompleteDerivative(f.ctx, job.CurrentLease(), target, artifact); e != nil {
		t.Fatal(e)
	}
	var blob string
	if e = f.pool.QueryRow(f.ctx, `SELECT blob_id::text FROM carlina.derivatives WHERE derivative_id=$1::uuid`, target.DerivativeID).Scan(&blob); e != nil {
		t.Fatal(e)
	}
	return artifact, blob, target.DerivativeID, target.Generation
}
func (f *derivativeReclaimFixture) advanceAndPublish(t *testing.T, body string) {
	t.Helper()
	mustDerivativeReclaimExec(t, f.ctx, f.pool, `UPDATE carlina.assets SET focal_revision=focal_revision+1 WHERE asset_id=$1::uuid`, f.asset)
	f.current, f.currentID, f.currentDerivative, f.currentGeneration = f.publish(t, body)
}
func (f *derivativeReclaimFixture) commit(t *testing.T, target DerivativeTarget, body string) DerivativeArtifact {
	t.Helper()
	body = "reclamation-synthetic-" + body
	hash := sha256.Sum256([]byte(body))
	digest := hex.EncodeToString(hash[:])
	key, e := storage.DerivativeObjectKey(f.library, target.Format.Key, target.Format.Extension, digest)
	if e != nil {
		t.Fatal(e)
	}
	stage, e := f.store.Stage(f.ctx, strings.NewReader(body), int64(len(body)))
	if e != nil {
		t.Fatal(e)
	}
	if _, e = f.store.Commit(f.ctx, stage, key); e != nil {
		t.Fatal(e)
	}
	return DerivativeArtifact{BackendKey: f.store.BackendKey(), ObjectKey: key, SHA256: digest, Bytes: int64(len(body)), MediaType: target.Format.MediaType, Width: min(target.SourceWidth, target.Recipe.Width), Height: min(target.SourceHeight, target.Recipe.Height), Encoder: "fixture", EncoderVersion: "reclaim-v1", ProfileSHA256: strings.Repeat("b", 64)}
}
func (f *derivativeReclaimFixture) preview(t *testing.T) DerivativeReclaimPreview {
	t.Helper()
	p, e := f.service.Preview(f.ctx, DerivativeReclaimRequest{LibraryID: f.library})
	if e != nil {
		t.Fatal(e)
	}
	return p
}
func (f *derivativeReclaimFixture) execute(t *testing.T, p DerivativeReclaimPreview) DerivativeReclaimResult {
	t.Helper()
	r, e := f.service.Execute(f.ctx, DerivativeReclaimRequest{LibraryID: f.library, ConfirmDigest: p.Digest})
	if e != nil {
		t.Fatal(e)
	}
	return r
}
func (f *derivativeReclaimFixture) leaveClaim(t *testing.T) {
	t.Helper()
	fault := &derivativeReclaimFaultStore{ObjectStore: f.store, guard: f.store, failBefore: true}
	service, e := NewDerivativeReclaimer(f.producer.repository, fault)
	if e != nil {
		t.Fatal(e)
	}
	p := f.preview(t)
	if _, e = service.Execute(f.ctx, DerivativeReclaimRequest{LibraryID: f.library, ConfirmDigest: p.Digest}); !errors.Is(e, ErrDerivativeReclaimUnavailable) {
		t.Fatalf("pending failure=%v", e)
	}
}
func (f *derivativeReclaimFixture) assertBlob(t *testing.T, id, want string, present bool) {
	t.Helper()
	var state, key string
	if e := f.pool.QueryRow(f.ctx, `SELECT state,object_key FROM carlina.blobs WHERE blob_id=$1::uuid`, id).Scan(&state, &key); e != nil {
		t.Fatal(e)
	}
	if state != want {
		t.Fatalf("blob state=%s want=%s", state, want)
	}
	_, e := f.store.Stat(f.ctx, key)
	if present && e != nil {
		t.Fatal(e)
	}
	if !present && !errors.Is(e, storage.ErrObjectNotFound) {
		t.Fatalf("object should be missing: %v", e)
	}
}
func (f *derivativeReclaimFixture) replacePhysical(t *testing.T, key, body string) {
	t.Helper()
	if e := f.store.Delete(f.ctx, key); e != nil {
		t.Fatal(e)
	}
	stage, e := f.store.Stage(f.ctx, strings.NewReader(body), int64(len(body)))
	if e != nil {
		t.Fatal(e)
	}
	if _, e = f.store.Commit(f.ctx, stage, key); e != nil {
		t.Fatal(e)
	}
}
func (f *derivativeReclaimFixture) pinReview(t *testing.T) {
	t.Helper()
	actor := f.preparation.actor
	mustDerivativeReclaimExec(t, f.ctx, f.pool, `INSERT INTO carlina.review_pregeneration_windows(session_id,generation,expires_at) VALUES($1::uuid,1,clock_timestamp()+interval '10 minutes')`, actor.SessionID)
	mustDerivativeReclaimExec(t, f.ctx, f.pool, `INSERT INTO carlina.review_pregeneration_claims(session_id,derivative_id,window_generation,expires_at) VALUES($1::uuid,$2::uuid,1,clock_timestamp()+interval '9 minutes')`, actor.SessionID, f.oldDerivative)
}
func (f *derivativeReclaimFixture) shareOld(t *testing.T) {
	t.Helper()
	// A legitimate fresh current-target publication of the exact old bytes adds
	// a second derivative reference. No derivative/history rows are fabricated.
	mustDerivativeReclaimExec(t, f.ctx, f.pool, `UPDATE carlina.assets SET focal_revision=focal_revision+1 WHERE asset_id=$1::uuid`, f.asset)
	_, _, _, _ = f.publish(t, "old")
	f.advanceAndPublish(t, "third")
	f.execute(t, f.preview(t))
}
func (f *derivativeReclaimFixture) facts(t *testing.T, includeBlobs bool) string {
	t.Helper()
	var value string
	if e := f.pool.QueryRow(f.ctx, `SELECT jsonb_build_array(
 (SELECT COALESCE(jsonb_agg(to_jsonb(d) ORDER BY derivative_id),'[]') FROM carlina.derivatives d WHERE library_id=$1::uuid),
 (SELECT COALESCE(jsonb_agg(to_jsonb(o) ORDER BY operation_id),'[]') FROM carlina.derivative_operations o WHERE library_id=$1::uuid),
 (SELECT COALESCE(jsonb_agg(to_jsonb(r) ORDER BY revision_id),'[]') FROM carlina.asset_revisions r WHERE library_id=$1::uuid),
 (SELECT COALESCE(jsonb_agg(to_jsonb(a) ORDER BY asset_id),'[]') FROM carlina.assets a WHERE library_id=$1::uuid),
 (SELECT COALESCE(jsonb_agg(to_jsonb(j) ORDER BY job_id),'[]') FROM carlina.jobs j WHERE job_id IN (SELECT job_id FROM carlina.derivatives WHERE library_id=$1::uuid)),
 (SELECT COALESCE(jsonb_agg(to_jsonb(b) ORDER BY binding_id),'[]') FROM carlina.library_derivative_policy_bindings b WHERE library_id=$1::uuid),
 CASE WHEN $2 THEN (SELECT COALESCE(jsonb_agg(to_jsonb(b) ORDER BY blob_id),'[]') FROM carlina.blobs b WHERE library_id=$1::uuid) ELSE '[]'::jsonb END)::text`, f.library, includeBlobs).Scan(&value); e != nil {
		t.Fatal(e)
	}
	return value
}
func (f *derivativeReclaimFixture) assertClaimImmutable(t *testing.T) {
	t.Helper()
	for _, sql := range []string{`UPDATE carlina.derivative_blob_reclamations SET state='claimed',outcome=NULL,completed_at=NULL WHERE library_id=$1::uuid`, `DELETE FROM carlina.derivative_blob_reclamations WHERE library_id=$1::uuid`, `UPDATE carlina.derivative_blob_reclamations SET byte_length=byte_length+1 WHERE library_id=$1::uuid`} {
		if _, e := f.pool.Exec(f.ctx, sql, f.library); e == nil {
			t.Fatal("reclamation immutable history mutation succeeded")
		}
	}
}
func mustDerivativeReclaimExec(t *testing.T, ctx context.Context, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, e := pool.Exec(ctx, sql, args...); e != nil {
		t.Fatal(e)
	}
}

type derivativeReclaimFaultStore struct {
	storage.ObjectStore
	guard                 storage.ReclamationGuard
	failBefore, failAfter bool
	entered               chan struct{}
	release               chan struct{}
	once                  sync.Once
}

func (s *derivativeReclaimFaultStore) WithReclamationGuard(ctx context.Context, effect func() error) error {
	return s.guard.WithReclamationGuard(ctx, effect)
}
func (s *derivativeReclaimFaultStore) Delete(ctx context.Context, key string) error {
	if s.entered != nil {
		s.once.Do(func() { close(s.entered) })
		select {
		case <-s.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if s.failBefore {
		return fmt.Errorf("private fixture failure before unlink")
	}
	if e := s.ObjectStore.Delete(ctx, key); e != nil {
		return e
	}
	if s.failAfter {
		return fmt.Errorf("private fixture failure after unlink")
	}
	return nil
}

// syntheticNextRevision is explicitly synthetic managed fixture setup, not a
// managed revision UI or native-inspection qualification. A new pending row is
// inserted; the old immutable revision is never rewritten. Inspection and all
// current derivative publication still use their real leased producers.
func (f *derivativeReclaimFixture) syntheticNextRevision(t *testing.T) {
	t.Helper()
	tx, e := f.pool.Begin(f.ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer rollback(tx)
	if _, e = tx.Exec(f.ctx, `SELECT 1 FROM carlina.libraries WHERE library_id=$1::uuid FOR UPDATE`, f.library); e != nil {
		t.Fatal(e)
	}
	if _, e = tx.Exec(f.ctx, `SELECT 1 FROM carlina.assets WHERE asset_id=$1::uuid FOR UPDATE`, f.asset); e != nil {
		t.Fatal(e)
	}
	var jobID, revisionID string
	if e = tx.QueryRow(f.ctx, `INSERT INTO carlina.jobs(queue,kind,payload,state,priority,max_attempts) VALUES('media','media.inspect','{}','queued',1000,5) RETURNING job_id::text`).Scan(&jobID); e != nil {
		t.Fatal(e)
	}
	if e = tx.QueryRow(f.ctx, `INSERT INTO carlina.asset_revisions(asset_id,library_id,blob_id,revision_number,source_filename,media_type,byte_length,sha256,state,width,height,source_width,source_height,orientation,inspection_job_id)
      SELECT asset_id,library_id,blob_id,revision_number+1,source_filename,media_type,byte_length,sha256,'pending_metadata',width,height,source_width,source_height,orientation,$2::uuid
      FROM carlina.asset_revisions WHERE revision_id=$1::uuid RETURNING revision_id::text`, f.producer.target.RevisionID, jobID).Scan(&revisionID); e != nil {
		t.Fatal(e)
	}
	if _, e = tx.Exec(f.ctx, `UPDATE carlina.assets SET current_revision_id=$2::uuid WHERE asset_id=$1::uuid`, f.asset, revisionID); e != nil {
		t.Fatal(e)
	}
	if e = tx.Commit(f.ctx); e != nil {
		t.Fatal(e)
	}
	claim, e := claimCatalogJobByID(f.ctx, f.pool, f.producer.jobs, jobID, "media", "media.inspect", "reclaim-revision-inspector", time.Minute)
	if e != nil {
		t.Fatal(e)
	}
	target, e := f.producer.repository.LoadInspectionTarget(f.ctx, claim.CurrentLease(), revisionID)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = f.producer.repository.CompleteInspection(f.ctx, claim.CurrentLease(), target, media.Inspection{Version: media.InspectionVersion, SourceWidth: 32, SourceHeight: 24, Width: 32, Height: 24, Orientation: 1, Warnings: []string{}}); e != nil {
		t.Fatal(e)
	}
	f.producer.target = inspectionTargetForRuntimeAcceptance(t, f.ctx, f.pool, revisionID)
}

func (f *derivativeReclaimFixture) missingVariant(t *testing.T) derivativeVariant {
	t.Helper()
	tx, e := f.pool.Begin(f.ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer rollback(tx)
	variants, e := loadAutomaticV2Variants(f.ctx, tx, f.producer.scope.PolicyID)
	if e != nil {
		t.Fatal(e)
	}
	for _, variant := range variants {
		if variant.RecipeKey == "dense" && variant.FormatKey == "avif" {
			variant.Priority = 600
			variant.ServiceLevel = "browsing"
			variant.Ordinal = 0
			return variant
		}
	}
	t.Fatal("fixture lacks missing current dense AVIF variant")
	return derivativeVariant{}
}

func waitForDerivativeReclaimAdmissionLock(t *testing.T, ctx context.Context, pool *pgxpool.Pool, pid uint32, admitted <-chan error) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		var blocked bool
		if e := pool.QueryRow(ctx, `SELECT COALESCE((SELECT wait_event_type='Lock' AND cardinality(pg_blocking_pids(pid))>0 FROM pg_stat_activity WHERE pid=$1),false)`, pid).Scan(&blocked); e != nil {
			t.Fatal(e)
		}
		if blocked {
			return
		}
		select {
		case e := <-admitted:
			t.Fatalf("actual admission completed before effect release: %v", e)
		case <-deadline.C:
			t.Fatal("actual admission was not observed waiting on PostgreSQL exclusion")
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-poll.C:
		}
	}
}

func waitForDerivativeReclaimBlobWait(t *testing.T, ctx context.Context, pool *pgxpool.Pool, holderPID uint32) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		var waiting bool
		if e := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND $1::integer=ANY(pg_blocking_pids(pid)) AND query LIKE 'SELECT TRUE FROM carlina.blobs WHERE blob_id=%')`, holderPID).Scan(&waiting); e != nil {
			t.Fatal(e)
		}
		if waiting {
			return
		}
		select {
		case <-deadline.C:
			t.Fatal("busy no-delete settlement did not wait on the held blob")
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-poll.C:
		}
	}
}

type derivativeReclaimSourceFixture struct {
	reclaim   *derivativeReclaimFixture
	authority catalogSourceVisibilityFixture
	inputs    []derivativeReclaimSourceInput
}
type derivativeReclaimSourceInput struct {
	blobID, key, sha string
	bytes            int64
}

// Reuse the existing source authority graph, including its live synthetic DAV
// selection/materialization/credential witnesses. No network or provider runs.
// Old/current derivative bytes and their leased publications are real. Source
// input payloads below are opaque nonprivate sentinels: this suite qualifies
// preservation and authority, not native decoding or Nextcloud delivery.
func newDerivativeReclaimSourceFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool) *derivativeReclaimSourceFixture {
	t.Helper()
	suffix := testsupport.Schema54Suffix("reclaim-source")
	backend := "catalog.reclaim-source." + suffix
	authority := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, backend)
	repository, e := New(pool)
	if e != nil {
		t.Fatal(e)
	}
	jobRepository, e := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if e != nil {
		t.Fatal(e)
	}
	store, e := storage.NewLocalStore(backend, t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	target := inspectionTargetForRuntimeAcceptance(t, ctx, pool, authority.SourceRevisionID)
	scope, e := loadExecutableDerivativePolicyScope(ctx, pool, authority.LibraryID)
	if e != nil {
		t.Fatal(e)
	}
	tx, e := pool.Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	variants, e := loadAutomaticV2Variants(ctx, tx, scope.PolicyID)
	if e != nil {
		rollback(tx)
		t.Fatal(e)
	}
	if e = tx.Commit(ctx); e != nil {
		t.Fatal(e)
	}
	var variant derivativeVariant
	// The legacy visibility fixture owns a catalogue/JPEG output. Use another
	// exact variant for both genuine publications, preserving that fixture fact.
	for _, v := range variants {
		if v.RecipeKey == "dense" && v.FormatKey == "jpeg" {
			variant = v
			break
		}
	}
	if variant.ID == "" {
		t.Fatal("source fixture lacks dense JPEG variant")
	}
	variant.Priority = 600
	variant.ServiceLevel = "browsing"
	variant.Ordinal = 0
	runtime, e := mediaruntime.NewRepository(pool)
	if e != nil {
		t.Fatal(e)
	}
	snapshot, e := runtime.ResolveActive(ctx)
	if e != nil {
		t.Fatal(e)
	}
	repository.SetMediaRuntimeFence(func(ctx context.Context, tx pgx.Tx) error { return runtime.CheckActiveInTransaction(ctx, tx, snapshot) })
	producer := &derivativeAvailableRecoveryFixture{ctx: ctx, pool: pool, repository: repository, jobs: jobRepository, store: store, fixture: authority, target: target, scope: scope, plan: []derivativeVariant{variant}, runtime: runtime, snapshot: snapshot}
	service, e := NewDerivativeReclaimer(repository, store)
	if e != nil {
		t.Fatal(e)
	}
	f := &derivativeReclaimFixture{ctx: ctx, pool: pool, library: authority.LibraryID, asset: authority.SourceAssetID, producer: producer, variant: variant, store: store, service: service}
	f.old, f.oldID, f.oldDerivative, _ = f.publish(t, "old")
	f.advanceAndPublish(t, "current")
	out := &derivativeReclaimSourceFixture{reclaim: f, authority: authority}
	rows, e := pool.Query(ctx, `SELECT blob_id::text,object_key,purpose FROM carlina.blobs WHERE library_id=$1::uuid AND purpose IN ('original','cache') ORDER BY blob_id`, authority.LibraryID)
	if e != nil {
		t.Fatal(e)
	}
	type input struct{ blob, key, purpose string }
	inputs := []input{}
	for rows.Next() {
		var value input
		if e = rows.Scan(&value.blob, &value.key, &value.purpose); e != nil {
			rows.Close()
			t.Fatal(e)
		}
		inputs = append(inputs, value)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		t.Fatal(e)
	}
	if len(inputs) != 2 {
		t.Fatalf("source input reference count=%d", len(inputs))
	}
	for _, value := range inputs {
		body := "reclaim-source-retained-" + value.purpose
		staged, e := store.Stage(ctx, strings.NewReader(body), int64(len(body)))
		if e != nil {
			t.Fatal(e)
		}
		if _, e = store.Commit(ctx, staged, value.key); e != nil {
			t.Fatal(e)
		}
		out.inputs = append(out.inputs, derivativeReclaimSourceInput{blobID: value.blob, key: value.key, sha: staged.SHA256, bytes: staged.Bytes})
	}
	return out
}
func (f *derivativeReclaimSourceFixture) assertInputsRetained(t *testing.T) {
	t.Helper()
	for _, input := range f.inputs {
		var available bool
		if e := f.reclaim.pool.QueryRow(f.reclaim.ctx, `SELECT state='available' AND purpose IN ('original','cache') FROM carlina.blobs WHERE blob_id=$1::uuid`, input.blobID).Scan(&available); e != nil {
			t.Fatal(e)
		}
		if !available {
			t.Fatal("original/cache source input availability changed")
		}
		missing, exact, e := f.reclaim.service.verify(f.reclaim.ctx, input.key, input.sha, input.bytes)
		if e != nil || missing || !exact {
			t.Fatalf("original/cache sentinel changed: missing=%t exact=%t error=%v", missing, exact, e)
		}
	}
}
func (f *derivativeReclaimSourceFixture) referenceSnapshot(t *testing.T) string {
	t.Helper()
	var result string
	if e := f.reclaim.pool.QueryRow(f.reclaim.ctx, `SELECT jsonb_build_array(
  (SELECT jsonb_agg(to_jsonb(b) ORDER BY blob_id) FROM carlina.blobs b WHERE b.library_id=$1::uuid AND b.purpose IN ('original','cache')),
  (SELECT jsonb_agg(to_jsonb(r) ORDER BY revision_id) FROM carlina.asset_revisions r WHERE r.library_id=$1::uuid),
  (SELECT jsonb_agg(to_jsonb(s) ORDER BY asset_id) FROM carlina.source_assets s WHERE s.library_id=$1::uuid),
  (SELECT jsonb_agg(to_jsonb(m) ORDER BY materialization_id) FROM carlina.source_materializations m WHERE m.library_id=$1::uuid))::text`, f.reclaim.library).Scan(&result); e != nil {
		t.Fatal(e)
	}
	return result
}
