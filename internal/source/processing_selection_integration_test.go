//go:build integration

package source

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialkeys"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestProcessingSelectionAgainstPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal("open processing selection database:", err)
	}
	defer pool.Close()
	fixture, err := testsupport.NewSchema54Fixture(ctx, pool, "processing."+strconv.FormatInt(time.Now().UnixNano(), 36))
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	coordinator := &Coordinator{repository: repository}
	session := identity.Session{ID: fixture.Actor.SessionID, User: identity.User{ID: fixture.Actor.UserID}}
	newBinding := func(rootID string) string {
		t.Helper()
		created, err := repository.createLocalBinding(ctx, session, CreateLocalBindingInput{LibraryID: fixture.LibraryID, RootID: rootID, RootPath: "/chosen", RootDirectoryFingerprint: strings.Repeat("2", 64)}, LocalRoot{ID: rootID, Fingerprint: strings.Repeat("1", 64)}, "processing-fixture")
		if err != nil {
			t.Fatal(err)
		}
		return created.Binding.ID
	}
	bindingID := newBinding("processing")
	otherBindingID := newBinding("processing-other")
	state, err := coordinator.GetProcessingSelection(ctx, session, bindingID, ProcessingEmbedding)
	if err != nil || state.SelectionGeneration != 0 || state.ActivePolicy != nil || len(state.Policies) != 0 || state.ActivatedAt != nil {
		t.Fatalf("default state=%+v err=%v", state, err)
	}
	noop, err := coordinator.ActivateProcessingSelection(ctx, session, bindingID, ProcessingEmbedding, ActivateProcessingSelectionInput{FollowGeneral: true}, "processing-noop")
	if err != nil || noop.Activated || noop.State.SelectionGeneration != 0 {
		t.Fatalf("default noop=%+v err=%v", noop, err)
	}
	var heads int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.source_processing_bindings`).Scan(&heads); err != nil || heads != 0 {
		t.Fatalf("no-op created head count=%d err=%v", heads, err)
	}

	var scanID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.source_scans(source_binding_id,authority_revision,selection_policy_id,selection_generation,selection_digest,state,pending_paths,started_by,completed_at)
		SELECT binding.source_binding_id,binding.authority_revision,policy.policy_id,binding.selection_generation,policy.definition_digest,'completed',ARRAY[]::text[],$2::uuid,clock_timestamp()
		FROM carlina.source_bindings binding JOIN carlina.source_selection_policies policy ON policy.policy_id=binding.active_policy_id WHERE binding.source_binding_id=$1::uuid RETURNING scan_id::text`, bindingID, session.User.ID).Scan(&scanID); err != nil {
		t.Fatal(err)
	}
	assets := map[string]string{}
	for _, path := range []string{"/Trips/a.jpg", "/Trips/a.raw", "/Private/secret.jpg"} {
		var objectID, assetID string
		if err := pool.QueryRow(ctx, `INSERT INTO carlina.source_objects(source_binding_id,library_id,external_id,identity_kind,path,name,is_collection,media_type,etag,content_length,state,seen_scan_id)
			VALUES($1::uuid,$2::uuid,$3,'local_statx',$4,$5,FALSE,'image/jpeg','test-etag',1,'active',$6::uuid) RETURNING source_object_id::text`, bindingID, fixture.LibraryID, "processing:"+path, "/chosen"+path, path[strings.LastIndex(path, "/")+1:], scanID).Scan(&objectID); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `INSERT INTO carlina.assets(library_id) VALUES($1::uuid) RETURNING asset_id::text`, fixture.LibraryID).Scan(&assetID); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO carlina.source_assets(source_object_id,source_binding_id,library_id,asset_id) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid)`, objectID, bindingID, fixture.LibraryID, assetID); err != nil {
			t.Fatal(err)
		}
		assets[path] = assetID
	}
	generalDefinition := SelectionDefinition{Name: "General", DefaultAction: SelectionInclude, CaseMode: SelectionCaseSensitive, Rules: []SelectionRule{{Action: SelectionExclude, Matcher: SelectionMatchPrefix, Pattern: "/Private"}}}
	general, err := repository.createSelectionPolicy(ctx, session, bindingID, CreateSelectionPolicyInput{Definition: generalDefinition}, "processing-general")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.activateSelectionPolicy(ctx, session, bindingID, general.Policy.ID, "processing-general-activate"); err != nil {
		t.Fatal(err)
	}
	var generalGeneration, authorityRevision int64
	if err := pool.QueryRow(ctx, `SELECT selection_generation,authority_revision FROM carlina.source_bindings WHERE source_binding_id=$1::uuid`, bindingID).Scan(&generalGeneration, &authorityRevision); err != nil {
		t.Fatal(err)
	}
	var generalDecisions string
	if err := pool.QueryRow(ctx, `SELECT string_agg(source_object_id::text||':'||policy_id::text||':'||action,',' ORDER BY source_object_id,policy_id) FROM carlina.source_selection_decisions WHERE source_binding_id=$1::uuid`, bindingID).Scan(&generalDecisions); err != nil {
		t.Fatal(err)
	}
	readSnapshot := func(purpose ProcessingPurpose) ProcessingSelectionSnapshot {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		snapshot, err := ReadProcessingSelectionTx(ctx, tx, bindingID, purpose)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	eligible := func(assetID string, snapshot ProcessingSelectionSnapshot, want bool) {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		got, err := ProcessingAssetEligibleTx(ctx, tx, assetID, fixture.LibraryID, snapshot)
		if err != nil || got != want {
			t.Fatalf("eligibility=%v want=%v error=%v", got, want, err)
		}
	}
	var managedAssetID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.assets(library_id) VALUES($1::uuid) RETURNING asset_id::text`, fixture.LibraryID).Scan(&managedAssetID); err != nil {
		t.Fatal(err)
	}
	zero := readSnapshot(ProcessingEmbedding)
	eligible(assets["/Trips/a.jpg"], zero, true)
	eligible(managedAssetID, zero, false)
	eligible(assets["/Private/secret.jpg"], zero, false)
	purposeDefinition := SelectionDefinition{Name: "Trips", DefaultAction: SelectionExclude, CaseMode: SelectionCaseFolded, Rules: []SelectionRule{
		{Action: SelectionInclude, Matcher: SelectionMatchPrefix, Pattern: "/Trips"},
		{Action: SelectionExclude, Matcher: SelectionMatchGlob, Pattern: "/**/*.raw"},
		{Action: SelectionInclude, Matcher: SelectionMatchPrefix, Pattern: "/Private"},
	}}
	created, err := coordinator.CreateProcessingSelectionPolicy(ctx, session, bindingID, ProcessingEmbedding, CreateSelectionPolicyInput{Definition: purposeDefinition}, "processing-create")
	if err != nil || !created.Created || created.Policy.Version != 1 {
		t.Fatalf("created=%+v err=%v", created, err)
	}
	renamed := purposeDefinition
	renamed.Name = "Same rules renamed"
	repeated, err := coordinator.CreateProcessingSelectionPolicy(ctx, session, bindingID, ProcessingEmbedding, CreateSelectionPolicyInput{Definition: renamed}, "processing-repeat")
	if err != nil || repeated.Created || repeated.Policy.ID != created.Policy.ID || repeated.Policy.Name != "Trips" {
		t.Fatalf("semantic create=%+v err=%v", repeated, err)
	}
	allDefinition := SelectionDefinition{Name: "All processing", DefaultAction: SelectionInclude, CaseMode: SelectionCaseSensitive}
	second, err := coordinator.CreateProcessingSelectionPolicy(ctx, session, bindingID, ProcessingEmbedding, CreateSelectionPolicyInput{Definition: allDefinition}, "processing-version-two")
	if err != nil || !second.Created || second.Policy.Version != 2 {
		t.Fatalf("second version=%+v err=%v", second, err)
	}
	for _, test := range []struct {
		binding string
		purpose ProcessingPurpose
	}{{otherBindingID, ProcessingEmbedding}, {bindingID, ProcessingVisualAnalysis}} {
		_, err := coordinator.ActivateProcessingSelection(ctx, session, test.binding, test.purpose, ActivateProcessingSelectionInput{PolicyID: created.Policy.ID}, "processing-crossed")
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("crossed policy error=%v", err)
		}
	}
	preview, err := coordinator.PreviewProcessingSelection(ctx, session, bindingID, ProcessingEmbedding, PreviewSelectionInput{PolicyID: created.Policy.ID, Samples: []string{"/Private/secret.jpg", "/trips/a.jpg"}})
	if err != nil || preview.InventoryTotal != 3 || preview.Evaluation.Evaluated != 3 || preview.Evaluation.Included != 1 || preview.Evaluation.Hidden != 1 || preview.CallerDecisions[0].Included || !preview.CallerDecisions[0].PurposeIncluded || preview.CallerDecisions[0].GeneralIncluded {
		t.Fatalf("preview=%+v err=%v", preview, err)
	}
	activated, err := coordinator.ActivateProcessingSelection(ctx, session, bindingID, ProcessingEmbedding, ActivateProcessingSelectionInput{PolicyID: created.Policy.ID}, "processing-activate")
	if err != nil || !activated.Activated || activated.State.SelectionGeneration != 1 {
		t.Fatalf("activation=%+v err=%v", activated, err)
	}
	one := readSnapshot(ProcessingEmbedding)
	eligible(assets["/Trips/a.jpg"], zero, false)
	eligible(assets["/Trips/a.jpg"], one, true)
	eligible(assets["/Trips/a.raw"], one, false)
	eligible(assets["/Private/secret.jpg"], one, false)
	if _, err := coordinator.ActivateProcessingSelection(ctx, session, bindingID, ProcessingEmbedding, ActivateProcessingSelectionInput{PolicyID: created.Policy.ID}, "processing-stale-noop"); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale no-op error=%v", err)
	}
	reset, err := coordinator.ActivateProcessingSelection(ctx, session, bindingID, ProcessingEmbedding, ActivateProcessingSelectionInput{FollowGeneral: true, ExpectedGeneration: 1}, "processing-reset")
	if err != nil || !reset.Activated || reset.State.SelectionGeneration != 2 || reset.State.ActivePolicy != nil {
		t.Fatalf("reset=%+v err=%v", reset, err)
	}
	eligible(assets["/Trips/a.jpg"], one, false)
	eligible(assets["/Trips/a.raw"], readSnapshot(ProcessingEmbedding), true)
	restored, err := coordinator.ActivateProcessingSelection(ctx, session, bindingID, ProcessingEmbedding, ActivateProcessingSelectionInput{PolicyID: created.Policy.ID, ExpectedGeneration: 2}, "processing-restore")
	if err != nil || restored.State.SelectionGeneration != 3 {
		t.Fatalf("restore=%+v err=%v", restored, err)
	}
	eligible(assets["/Trips/a.jpg"], one, false) // Policy ID matches again; generation still fences ABA.
	if visual := readSnapshot(ProcessingVisualAnalysis); visual.Generation != 0 || visual.PolicyID != "" {
		t.Fatalf("embedding changed visual scope: %+v", visual)
	}
	assertProcessingSQLRejected(t, ctx, pool, `UPDATE carlina.source_processing_policies SET version=2 WHERE policy_id=$1::uuid`, created.Policy.ID)
	assertProcessingSQLRejected(t, ctx, pool, `DELETE FROM carlina.source_processing_policies WHERE policy_id=$1::uuid`, created.Policy.ID)
	assertProcessingSQLRejected(t, ctx, pool, `DELETE FROM carlina.source_processing_bindings WHERE source_binding_id=$1::uuid`, bindingID)
	assertProcessingSQLRejected(t, ctx, pool, `UPDATE carlina.source_processing_bindings SET generation=1 WHERE source_binding_id=$1::uuid`, bindingID)
	var afterGeneration, afterAuthority int64
	var afterDecisions string
	if err := pool.QueryRow(ctx, `SELECT selection_generation,authority_revision FROM carlina.source_bindings WHERE source_binding_id=$1::uuid`, bindingID).Scan(&afterGeneration, &afterAuthority); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT string_agg(source_object_id::text||':'||policy_id::text||':'||action,',' ORDER BY source_object_id,policy_id) FROM carlina.source_selection_decisions WHERE source_binding_id=$1::uuid`, bindingID).Scan(&afterDecisions); err != nil {
		t.Fatal(err)
	}
	if afterGeneration != generalGeneration || afterAuthority != authorityRevision || afterDecisions != generalDecisions {
		t.Fatal("processing activation changed general source authority")
	}
	// Preview evaluates one bounded subset and reports the full current total.
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.source_objects(source_binding_id,library_id,external_id,identity_kind,path,name,is_collection,media_type,etag,content_length,state,seen_scan_id)
		SELECT $1::uuid,$2::uuid,'processing-bulk:'||n::text,'local_statx','/chosen/Bulk/'||n::text||'.jpg',n::text||'.jpg',FALSE,'image/jpeg','test-bulk',1,'active',$3::uuid
		FROM generate_series(1,$4) n`, bindingID, fixture.LibraryID, scanID, maximumPreviewSelectionObjects+1); err != nil {
		t.Fatal(err)
	}
	bounded, err := coordinator.PreviewProcessingSelection(ctx, session, bindingID, ProcessingEmbedding, PreviewSelectionInput{PolicyID: created.Policy.ID})
	if err != nil || bounded.InventoryTotal != int64(maximumPreviewSelectionObjects+4) || bounded.Evaluation.Evaluated != maximumPreviewSelectionObjects || !bounded.Evaluation.Truncated || len(bounded.InventorySamples) != maximumPreviewSelectionPaths {
		t.Fatalf("bounded preview total=%d evaluated=%d truncated=%v samples=%d err=%v", bounded.InventoryTotal, bounded.Evaluation.Evaluated, bounded.Evaluation.Truncated, len(bounded.InventorySamples), err)
	}
	// DAV activation must retain both connector ownership and an active app password.
	cipher, err := identity.NewCredentialCipher("processing-test", []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := identity.NewCredentialKeyring(cipher)
	if err != nil {
		t.Fatal(err)
	}
	keyService, err := credentialkeys.NewService(pool, repository.jobs, keyring)
	if err != nil {
		t.Fatal(err)
	}
	if err := keyService.Synchronize(ctx); err != nil {
		t.Fatal(err)
	}
	davTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	originID, err := testsupport.EnsureNextcloudOriginPin(ctx, davTx, "https://processing.example.test")
	if err != nil {
		_ = davTx.Rollback(ctx)
		t.Fatal(err)
	}
	var connectorID, davBindingID, credentialID string
	if err := davTx.QueryRow(ctx, `INSERT INTO carlina.connector_accounts(user_id,provider,server_url,origin_revision_id,external_subject,login_name)
		VALUES($1::uuid,'nextcloud','https://processing.example.test',$2::uuid,'processing-user','processing-login') RETURNING connector_account_id::text`, session.User.ID, originID).Scan(&connectorID); err != nil {
		_ = davTx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := davTx.QueryRow(ctx, `INSERT INTO carlina.connector_credentials(connector_account_id,secret_kind,key_id,nonce,ciphertext)
		VALUES($1::uuid,'app_password','processing-test',decode(repeat('a',24),'hex'),decode(repeat('b',36),'hex')) RETURNING credential_id::text`, connectorID).Scan(&credentialID); err != nil {
		_ = davTx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := davTx.QueryRow(ctx, `INSERT INTO carlina.source_grants(connector_account_id,library_id,root_path)
		VALUES($1::uuid,$2::uuid,'/Photos') RETURNING source_grant_id::text`, connectorID, fixture.LibraryID).Scan(&davBindingID); err != nil {
		_ = davTx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := davTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	davPolicy, err := coordinator.CreateProcessingSelectionPolicy(ctx, session, davBindingID, ProcessingVisualAnalysis, CreateSelectionPolicyInput{Definition: purposeDefinition}, "processing-dav-create")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.ActivateProcessingSelection(ctx, session, davBindingID, ProcessingVisualAnalysis, ActivateProcessingSelectionInput{PolicyID: davPolicy.Policy.ID}, "processing-dav-activate"); err != nil {
		t.Fatal(err)
	}
	// Match terminal credential retirement: erase the envelope and advance its
	// version along with revocation, retaining no partial encrypted material.
	if _, err := pool.Exec(ctx, `UPDATE carlina.connector_credentials
		SET state='revoked',key_id=NULL,nonce=NULL,ciphertext=NULL,
			envelope_version=envelope_version+1,revoked_at=clock_timestamp()
		WHERE credential_id=$1::uuid`, credentialID); err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.ActivateProcessingSelection(ctx, session, davBindingID, ProcessingVisualAnalysis, ActivateProcessingSelectionInput{FollowGeneral: true, ExpectedGeneration: 1}, "processing-no-credential"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("credential loss error=%v", err)
	}
	// The helper checks a scope witness only; principal authorization stays with callers.
	if _, err := pool.Exec(ctx, `UPDATE carlina.source_objects SET state='missing',missing_at=clock_timestamp() WHERE source_binding_id=$1::uuid AND path='/chosen/Trips/a.jpg'`, bindingID); err == nil {
		eligible(assets["/Trips/a.jpg"], readSnapshot(ProcessingEmbedding), false)
	} else {
		t.Fatal("set current source mutation fence:", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.library_memberships SET role='contributor' WHERE library_id=$1::uuid AND user_id=$2::uuid`, fixture.LibraryID, session.User.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.ActivateProcessingSelection(ctx, session, bindingID, ProcessingEmbedding, ActivateProcessingSelectionInput{FollowGeneral: true, ExpectedGeneration: 3}, "processing-no-manager"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("membership loss error=%v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.library_memberships SET role='owner' WHERE library_id=$1::uuid AND user_id=$2::uuid`, fixture.LibraryID, session.User.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='test.revoked' WHERE session_id=$1::uuid`, session.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.ActivateProcessingSelection(ctx, session, bindingID, ProcessingEmbedding, ActivateProcessingSelectionInput{FollowGeneral: true, ExpectedGeneration: 3}, "processing-no-principal"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("principal loss error=%v", err)
	}
}

func assertProcessingSQLRejected(t *testing.T, ctx context.Context, pool *pgxpool.Pool, statement string, args ...any) {
	t.Helper()
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, statement, args...); err == nil {
		t.Fatal("immutable/generation mutation unexpectedly accepted")
	}
}
