//go:build integration && linux

package source_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/consents"
	"github.com/lukaszliniewicz/carlina-gallery/internal/faces"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

func snapshotPart(t *testing.T, g *gallery, query string, arguments ...any) string {
	t.Helper()
	var text string
	if err := g.pool.QueryRow(t.Context(), query, arguments...).Scan(&text); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	return text
}

// sourceTables returns the rows of a source, its files, folders and photos as they
// are, including whether they were written since the last snapshot.
func sourceTables(t *testing.T, g *gallery, bindingID string, withRevisions bool) string {
	t.Helper()
	parts := []string{
		snapshotPart(t, g, `SELECT COALESCE(string_agg(b.xmin::text || row_to_json(b)::text, E'\n' ORDER BY b.source_binding_id), '')
			FROM carlina.source_bindings AS b WHERE b.source_binding_id = $1::uuid`, bindingID),
		snapshotPart(t, g, `SELECT COALESCE(string_agg(o.xmin::text || row_to_json(o)::text, E'\n' ORDER BY o.source_object_id), '')
			FROM carlina.source_objects AS o WHERE o.source_binding_id = $1::uuid`, bindingID),
		snapshotPart(t, g, `SELECT COALESCE(string_agg(f.xmin::text || row_to_json(f)::text, E'\n' ORDER BY f.folder_id), '')
			FROM carlina.source_folders AS f WHERE f.source_binding_id = $1::uuid`, bindingID),
		snapshotPart(t, g, `SELECT COALESCE(string_agg(a.xmin::text || row_to_json(a)::text, E'\n' ORDER BY a.asset_id), '')
			FROM carlina.assets AS a WHERE a.asset_id IN (
				SELECT attached.asset_id FROM carlina.source_assets AS attached WHERE attached.source_binding_id = $1::uuid)`, bindingID),
		snapshotPart(t, g, `SELECT COALESCE(string_agg(s.xmin::text || row_to_json(s)::text, E'\n' ORDER BY s.asset_id), '')
			FROM carlina.source_assets AS s WHERE s.source_binding_id = $1::uuid`, bindingID),
	}
	if withRevisions {
		parts = append(parts, snapshotPart(t, g, `SELECT COALESCE(string_agg(r.xmin::text || row_to_json(r)::text, E'\n' ORDER BY r.revision_id), '')
			FROM carlina.asset_revisions AS r WHERE r.asset_id IN (
				SELECT attached.asset_id FROM carlina.source_assets AS attached WHERE attached.source_binding_id = $1::uuid)`, bindingID))
	}
	return strings.Join(parts, "\n")
}

func TestChangeOverOldImportWritesNothing(t *testing.T) {
	g := newChanging(t)
	g.source = g.nextcloud
	readyForChangeOver(t, g.gallery)
	g.gallery.save(t, "cloud:a.jpg", "a", 0)
	putLocal(t, g.gallery, "a.jpg", "a", 0, 0)
	g.scan(t)
	if _, err := g.sources.TopUpImports(t.Context()); err != nil {
		t.Fatal(err)
	}
	var changeErr error
	var afterChangeOver string
	g.before("FOR UPDATE OF binding", func() {
		look, _, err := changeOverCall(t, g.gallery)
		if err != nil {
			changeErr = fmt.Errorf("change over: %w (look %+v)", err, look)
			return
		}
		afterChangeOver = sourceTables(t, g.gallery, g.nextcloud, true)
	})
	g.fetch(t)
	g.before("", nil)
	if changeErr != nil {
		t.Fatal(changeErr)
	}
	if afterChangeOver == "" {
		t.Fatal("the old import did not reach the cache attachment")
	}
	if after := sourceTables(t, g.gallery, g.nextcloud, true); after != afterChangeOver {
		t.Fatal("the old import wrote to the source or its photos after the change-over")
	}
	if count := number(t, g.gallery, `SELECT count(*) FROM carlina.asset_revisions`); count != 0 {
		t.Fatalf("the old import made %d photo versions", count)
	}
	if count := number(t, g.gallery, `SELECT count(*) FROM carlina.source_objects WHERE source_binding_id = $1::uuid AND handled_version IS NOT NULL`, g.nextcloud); count != 0 {
		t.Fatal("the old import marked the file as handled")
	}
	// The next import takes the photo from the disk.
	g.work(t)
	g.wantPhotos(t, map[string]string{"a.jpg": "a"})
	if count := number(t, g.gallery, `SELECT count(*) FROM carlina.asset_revisions`); count != 1 {
		t.Fatalf("there are %d photo versions, want 1", count)
	}
}

func TestChangeOverOldCachedImportPublishesItsPhoto(t *testing.T) {
	for name, disk := range map[string]string{"same file": "a", "file changed on disk": "edited"} {
		t.Run(name, func(t *testing.T) {
			g := newGallery(t)
			readyForChangeOver(t, g)
			g.save(t, "cloud:a.jpg", "a", 0)
			putLocal(t, g, "a.jpg", "a", 0, 0)
			g.scan(t)
			if _, err := g.sources.TopUpImports(t.Context()); err != nil {
				t.Fatal(err)
			}
			g.fetch(t)
			if count := number(t, g, `SELECT count(*) FROM carlina.asset_revisions WHERE state = 'pending_metadata'`); count != 1 {
				t.Fatalf("pending revisions = %d", count)
			}
			repository, err := catalog.NewWithJobs(g.pool, g.queue)
			if err != nil {
				t.Fatal(err)
			}
			job, found, err := g.queue.ClaimKind(t.Context(), "media", "media.inspect", "old-inspection")
			if err != nil || !found {
				t.Fatalf("claim old inspection: found=%t err=%v", found, err)
			}
			var payload struct {
				RevisionID string `json:"revision_id"`
			}
			if err := json.Unmarshal(job.Payload, &payload); err != nil {
				t.Fatal(err)
			}
			target, err := repository.LoadInspectionTarget(t.Context(), job.CurrentLease(), payload.RevisionID)
			if err != nil {
				t.Fatal(err)
			}
			input, err := repository.AcquireRevisionSourceInput(t.Context(), job.CurrentLease(), payload.RevisionID)
			if err != nil {
				t.Fatalf("old inspection input: %v", err)
			}
			if input.Hold != nil {
				defer func() {
					if err := repository.ReleaseSourceInput(context.Background(), *input.Hold); err != nil {
						t.Errorf("release source input: %v", err)
					}
				}()
			}
			photo := assetByFile(t, g)["a.jpg"]
			if photo == "" {
				t.Fatal("the photo is not there before the change-over")
			}
			mustChangeOver(t, g)
			g.cloud.Requests()
			if disk != "a" {
				putLocal(t, g, "a.jpg", disk, 1, 0)
			}
			completed, err := repository.CompleteInspection(t.Context(), job.CurrentLease(), target, media.Inspection{
				Version: media.InspectionVersion, SourceWidth: 3, SourceHeight: 2, Width: 3, Height: 2, Orientation: 1,
			}, previews.Finished{}, faces.Finished{})
			if err != nil || completed.State != "succeeded" {
				t.Fatalf("old inspection completion = %+v, %v", completed, err)
			}
			g.work(t)
			if requests := g.cloud.Requests(); len(requests) != 0 {
				t.Fatalf("Nextcloud was asked after change-over: %v", requests)
			}
			g.wantPhotos(t, map[string]string{"a.jpg": disk})
			if count := number(t, g, `SELECT count(*) FROM carlina.assets`); count != 1 {
				t.Fatalf("there are %d photos, want 1", count)
			}
			if got := assetByFile(t, g)["a.jpg"]; got != photo {
				t.Fatalf("the photo is now %s, want %s", got, photo)
			}
			revisions := number(t, g, `SELECT count(*) FROM carlina.asset_revisions WHERE asset_id = $1::uuid`, photo)
			if disk == "a" && revisions != 1 {
				t.Fatalf("there are %d photo versions, want 1", revisions)
			}
			if disk != "a" && revisions < 2 {
				t.Fatalf("there are %d photo versions, want the old and the changed one", revisions)
			}
			if waiting := number(t, g, `SELECT count(*) FROM carlina.source_objects WHERE source_binding_id = $1::uuid
				AND handled_version IS DISTINCT FROM version AND state = 'active' AND mutation_state = 'active'`, g.nextcloud); waiting != 0 {
				t.Fatalf("%d files wait to be imported", waiting)
			}
		})
	}
}

func TestChangeOverOldSelectionActivationWritesNothing(t *testing.T) {
	g := newGallery(t)
	readyForChangeOver(t, g)
	for index := 1; index <= 501; index++ {
		putLocal(t, g, fmt.Sprintf("photo-%d.jpg", index), "x", 0, 0)
	}
	g.exec(t, `
		INSERT INTO carlina.source_objects (
			source_binding_id, source_grant_id, connector_account_id, library_id,
			external_id, identity_kind, path, name, media_type, etag, content_length, modified_at
		)
		SELECT $1::uuid, $1::uuid, $2::uuid, $3::uuid,
			'fileid:' || number, 'fileid', '/Photos/photo-' || number || '.jpg', 'photo-' || number || '.jpg',
			'image/jpeg', '"etag-' || number || '"', $4, $5
		FROM generate_series(1, 501) AS number`, g.nextcloud, g.account, g.library, len(jpegHeader)+1, photoTime)
	policy, err := g.sources.CreateSelectionPolicy(t.Context(), g.session, g.nextcloud, source.CreateSelectionPolicyInput{
		Definition: source.SelectionDefinition{
			Name: "One photo", DefaultAction: source.SelectionExclude, CaseMode: source.SelectionCaseSensitive,
			Rules: []source.SelectionRule{{Action: source.SelectionInclude, Matcher: source.SelectionMatchExact, Pattern: "/photo-001.jpg"}},
		},
	}, "change-over-activation")
	if err != nil {
		t.Fatal(err)
	}
	state, err := g.sources.GetSelection(t.Context(), g.session, g.nextcloud)
	if err != nil {
		t.Fatal(err)
	}
	started, err := g.sources.ActivateSelectionPolicy(t.Context(), g.session, g.nextcloud, policy.Policy.ID, "change-over-activation", nil)
	if err != nil || started.Activation == nil || started.Activated {
		t.Fatalf("start activation = %+v, %v", started, err)
	}
	var decisionsBefore string
	if err := g.pool.QueryRow(t.Context(), `SELECT count(*)::text FROM carlina.source_selection_decisions WHERE policy_id = $1::uuid`, policy.Policy.ID).Scan(&decisionsBefore); err != nil {
		t.Fatal(err)
	}
	mustChangeOver(t, g)
	job, found, err := g.queue.ClaimKind(t.Context(), "source", "source.selection_activate", "change-over-activation")
	if err != nil || !found {
		t.Fatalf("claim activation job: found=%t err=%v", found, err)
	}
	var payload source.SelectionActivationJob
	if err := json.Unmarshal(job.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if _, err := g.sources.ProcessSelectionActivationBatch(t.Context(), job.CurrentLease(), payload); !errors.Is(err, source.ErrConflict) {
		t.Fatalf("old selection activation batch = %v, want conflict", err)
	}
	if count := number(t, g, `SELECT count(*) FROM carlina.source_selection_decisions WHERE policy_id = $1::uuid`, policy.Policy.ID); fmt.Sprint(count) != decisionsBefore {
		t.Fatal("the old selection activation wrote decisions after the change-over")
	}
	after, err := g.sources.GetSelection(t.Context(), g.session, g.nextcloud)
	if err != nil {
		t.Fatal(err)
	}
	if after.ActivePolicy.ID != state.ActivePolicy.ID || after.SelectionGeneration != state.SelectionGeneration {
		t.Fatal("the old selection activation changed the active selection")
	}
	if work := number(t, g, `SELECT count(*) FROM carlina.source_selection_activation_work WHERE work_id = $1::uuid AND state = 'completed'`, started.Activation.ID); work != 0 {
		t.Fatal("the old selection activation completed")
	}
}

func TestChangeOverNoLongerDependsOnNextcloud(t *testing.T) {
	g := newGallery(t)
	readyForChangeOver(t, g)
	g.save(t, "cloud:a.jpg", "a", 0)
	putLocal(t, g, "a.jpg", "a", 0, 0)
	g.work(t)
	before := assetByFile(t, g)
	mustChangeOver(t, g)
	// Nextcloud is switched off, and the account's password is refused.
	g.exec(t, `UPDATE carlina.settings SET value = jsonb_build_object('url', '', 'own_network', false) WHERE topic = 'nextcloud'`)
	g.exec(t, `UPDATE carlina.connector_accounts SET state = 'reauthorization_required', updated_at = clock_timestamp() WHERE connector_account_id = $1::uuid`, g.account)
	g.exec(t, `UPDATE carlina.connector_credentials SET state = 'superseded', revoked_at = clock_timestamp()
		WHERE connector_account_id = $1::uuid AND state = 'active'`, g.account)
	g.cloud.Requests()
	putLocal(t, g, "b.jpg", "b", 1, 0)
	g.work(t)
	if requests := g.cloud.Requests(); len(requests) != 0 {
		t.Fatalf("Nextcloud was asked after change-over: %v", requests)
	}
	after := assetByFile(t, g)
	if after["a.jpg"] != before["a.jpg"] || after["b.jpg"] == "" {
		t.Fatalf("photos after the change-over = %v, before = %v", after, before)
	}
	g.wantAvailable(t, g.nextcloud)

	// Disconnecting the account leaves the folder and its photos alone.
	if err := g.people.RevokeNextcloudConnector(t.Context(), g.session, g.account, "test"); err != nil {
		t.Fatal(err)
	}
	g.wantPhotos(t, map[string]string{"a.jpg": "a", "b.jpg": "b"})
	if got := assetByFile(t, g); got["a.jpg"] != before["a.jpg"] || got["b.jpg"] != after["b.jpg"] {
		t.Fatalf("photos after disconnecting = %v", got)
	}
	g.wantAvailable(t, g.nextcloud)
	if count := number(t, g, `SELECT count(*) FROM carlina.source_bindings WHERE source_binding_id = $1::uuid AND kind = 'local_readonly' AND state = 'active'`, g.nextcloud); count != 1 {
		t.Fatal("disconnecting the account changed the folder")
	}
	g.work(t)
	g.wantPhotos(t, map[string]string{"a.jpg": "a", "b.jpg": "b"})
}

func TestChangeOverLetsTheNextcloudFolderBeAddedAgain(t *testing.T) {
	g := newGallery(t)
	readyForChangeOver(t, g)
	g.save(t, "cloud:a.jpg", "a", 0)
	putLocal(t, g, "a.jpg", "a", 0, 0)
	g.work(t)
	photo := assetByFile(t, g)["a.jpg"]
	if photo == "" {
		t.Fatal("the photo is not there before the change-over")
	}
	mustChangeOver(t, g)
	again, err := g.sources.CreateGrant(t.Context(), g.session, source.CreateGrantInput{
		ConnectorAccountID: g.account, LibraryID: g.library, RootPath: cloudFolder}, "again")
	if err != nil {
		t.Fatalf("add the folder to Nextcloud again: %v", err)
	}
	if !again.Created || again.Grant.ID == g.nextcloud || again.Grant.Kind != "nextcloud_dav" || again.Grant.State != "active" {
		t.Fatalf("new grant = %+v", again.Grant)
	}
	if count := number(t, g, `SELECT count(*) FROM carlina.source_grants WHERE connector_account_id = $1::uuid AND library_id = $2::uuid AND root_path = $3 AND changed_over_at IS NULL AND state = 'active'`, g.account, g.library, cloudFolder); count != 1 {
		t.Fatalf("active grants for the path = %d", count)
	}
	if count := number(t, g, `SELECT count(*) FROM carlina.source_grants WHERE source_grant_id = $1::uuid AND state = 'revoked' AND changed_over_at IS NOT NULL`, g.nextcloud); count != 1 {
		t.Fatal("the old grant is not kept as changed over")
	}
	g.work(t)
	if count := number(t, g, `SELECT count(*) FROM carlina.assets AS asset JOIN carlina.source_assets AS attached USING (asset_id) WHERE attached.source_binding_id = $1::uuid`, again.Grant.ID); count != 1 {
		t.Fatalf("the new source has %d photos, want 1", count)
	}
	if got := number(t, g, `SELECT count(*) FROM carlina.assets WHERE asset_id = $1::uuid`, photo); got != 1 {
		t.Fatal("the photo of the changed-over folder was lost")
	}
}

func TestChangeOverKeepsTheNextcloudListenerDormant(t *testing.T) {
	g := newGallery(t)
	readyForChangeOver(t, g)
	g.save(t, "cloud:a.jpg", "a", 0)
	putLocal(t, g, "a.jpg", "a", 0, 0)
	g.work(t)
	mustChangeOver(t, g)
	var listener, account, path string
	if err := g.pool.QueryRow(t.Context(), `
		SELECT listener_id::text, connector_account_id::text, nextcloud_path
		FROM carlina.change_listeners WHERE source_binding_id = $1::uuid`, g.nextcloud).Scan(&listener, &account, &path); err != nil {
		t.Fatal(err)
	}
	if account != g.account || path != cloudFolder {
		t.Fatalf("listener = account %s path %s", account, path)
	}
	listed := func() *source.NextcloudFolder {
		t.Helper()
		bindings, err := g.sources.ListBindings(t.Context(), g.session)
		if err != nil {
			t.Fatal(err)
		}
		for _, binding := range bindings {
			if binding.ID == g.nextcloud {
				return binding.NextcloudFolder
			}
		}
		t.Fatal("the changed-over binding is not listed")
		return nil
	}
	if folder := listed(); folder != nil {
		t.Fatalf("the listener is shown while may_change is off: %+v", folder)
	}
	if _, err := g.sources.SetMayChange(t.Context(), g.session, g.nextcloud, true, "test"); err != nil {
		t.Fatal(err)
	}
	folder := listed()
	if folder == nil || folder.ConnectorAccountID != g.account || folder.Account != "person" || folder.Path != cloudFolder {
		t.Fatalf("listener after allowing changes = %+v", folder)
	}
	var root string
	if err := g.pool.QueryRow(t.Context(), `SELECT folder_id::text FROM carlina.source_folders
		WHERE source_binding_id = $1::uuid AND parent_id IS NULL`, g.nextcloud).Scan(&root); err != nil {
		t.Fatal(err)
	}
	if _, err := g.sources.MakeFolder(t.Context(), g.session, root, "Fresh", "test"); err != nil {
		t.Fatal(err)
	}
	var from, to *string
	var isFolder bool
	if err := g.pool.QueryRow(t.Context(), `SELECT from_path, to_path, is_folder FROM carlina.unheard_changes
		WHERE listener_id = $1::uuid`, listener).Scan(&from, &to, &isFolder); err != nil {
		t.Fatal(err)
	}
	if from != nil || to == nil || *to != "/Fresh" || !isFolder {
		t.Fatalf("unheard change = from %v to %v folder %t", from, to, isFolder)
	}
}

func TestChangeOverEndsConsentOfTheNextcloudPerson(t *testing.T) {
	g := newGallery(t)
	readyForChangeOver(t, g)
	g.save(t, "cloud:a.jpg", "a", 0)
	putLocal(t, g, "a.jpg", "a", 0, 0)
	g.work(t)
	// The person whose Nextcloud it is manages the library; somebody else owns it.
	owner := g.person(t, "owner", "user", "owner")
	g.exec(t, `UPDATE carlina.users SET system_role = 'admin' WHERE user_id = $1::uuid`, g.session.User.ID)
	g.exec(t, `UPDATE carlina.library_memberships SET role = 'manager' WHERE user_id = $1::uuid AND library_id = $2::uuid`, g.session.User.ID, g.library)
	var provider string
	if err := g.pool.QueryRow(t.Context(), `
		INSERT INTO carlina.embedding_provider_profiles (provider_key, kind, display_name, config_digest, requires_disclosure, state)
		VALUES ('far', 'vertex', 'Example', repeat('a', 64), TRUE, 'active') RETURNING provider_id::text`).Scan(&provider); err != nil {
		t.Fatal(err)
	}
	service := consents.New(g.pool)
	if err := service.Give(t.Context(), consents.Actor{UserID: g.session.User.ID, SessionID: g.session.ID, RequestID: "test"},
		g.library, "far", false, []string{g.nextcloud}); err != nil {
		t.Fatal(err)
	}
	allowed := func() []string {
		t.Helper()
		found := []string{}
		for _, purpose := range []source.ProcessingPurpose{source.ProcessingEmbedding, source.ProcessingVisualAnalysis} {
			parts, err := consents.Allowed(t.Context(), g.pool, provider, purpose, []string{g.library})
			if err != nil {
				t.Fatal(err)
			}
			names := []string{}
			for _, part := range parts {
				names = append(names, part.SourceID)
			}
			found = append(found, fmt.Sprintf("%s:%v", purpose, names))
		}
		return found
	}
	if got := allowed(); !strings.Contains(strings.Join(got, " "), g.nextcloud) {
		t.Fatalf("allowed before change-over = %v", got)
	}
	mustChangeOver(t, g)
	if got := allowed(); strings.Contains(strings.Join(got, " "), g.nextcloud) {
		t.Fatalf("allowed after change-over = %v", got)
	}
	approval := func(user string) consents.Approval {
		t.Helper()
		approvals, err := consents.Approvals(t.Context(), g.pool, user, g.library, provider, source.ProcessingEmbedding)
		if err != nil {
			t.Fatal(err)
		}
		for _, one := range approvals {
			if one.SourceID == g.nextcloud {
				return one
			}
		}
		t.Fatalf("no approval for the source in %+v", approvals)
		return consents.Approval{}
	}
	if got := approval(g.session.User.ID); got.Allowed || !got.Outdated || got.Yours {
		t.Errorf("approval of the Nextcloud person = %+v, want outdated and not theirs", got)
	}
	if got := approval(owner.User.ID); got.Allowed || !got.Outdated || !got.Yours {
		t.Errorf("approval of the library owner = %+v, want outdated and theirs", got)
	}
}

func TestChangeOverKeepsSelectionRules(t *testing.T) {
	g := newGallery(t)
	readyForChangeOver(t, g)
	g.save(t, "cloud:keep/a.jpg", "a", 0)
	g.save(t, "cloud:secret/b.jpg", "b", 1)
	putLocal(t, g, "keep/a.jpg", "a", 0, 0)
	putLocal(t, g, "secret/b.jpg", "b", 1, 0)
	policy, err := g.sources.CreateSelectionPolicy(t.Context(), g.session, g.nextcloud, source.CreateSelectionPolicyInput{
		Definition: source.SelectionDefinition{Name: "Without secrets", DefaultAction: source.SelectionInclude,
			CaseMode: source.SelectionCaseSensitive,
			Rules:    []source.SelectionRule{{Action: source.SelectionExclude, Matcher: source.SelectionMatchPrefix, Pattern: "/secret"}}},
	}, "folder-rules")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.sources.ActivateSelectionPolicy(t.Context(), g.session, g.nextcloud, policy.Policy.ID, "folder-rules", nil); err != nil {
		t.Fatal(err)
	}
	g.work(t)
	g.wantPhotos(t, map[string]string{"cloud:keep/a.jpg": "a"})
	mustChangeOver(t, g)
	g.work(t)
	g.wantPhotos(t, map[string]string{"keep/a.jpg": "a"})
	if count := number(t, g, `SELECT count(*) FROM carlina.source_selection_decisions
		WHERE source_binding_id = $1::uuid AND normalized_path = '/secret/b.jpg' AND action = 'exclude'`, g.nextcloud); count != 1 {
		t.Fatal("the folder rule was lost")
	}
	putLocal(t, g, "keep/c.jpg", "c", 2, 0)
	putLocal(t, g, "secret/d.jpg", "d", 3, 0)
	g.work(t)
	g.wantPhotos(t, map[string]string{"keep/a.jpg": "a", "keep/c.jpg": "c"})
}

func TestChangeOverNoticesAChangeInTheSameSecondAfterTheFirstScan(t *testing.T) {
	for name, interrupted := range map[string]bool{"at its end": false, "before its end": true} {
		t.Run(name, func(t *testing.T) {
			g := newGallery(t)
			readyForChangeOver(t, g)
			g.save(t, "cloud:a.jpg", "a", 0)
			putLocal(t, g, "a.jpg", "a", 0, 100*time.Millisecond)
			g.scan(t)
			mustChangeOver(t, g)
			g.work(t)
			g.wantPhotos(t, map[string]string{"a.jpg": "a"})
			if interrupted { // Only the end of a scan changes this.
				g.exec(t, `UPDATE carlina.source_bindings SET compare_in_whole_seconds = TRUE`)
			}
			// The file changes to the same size, in the same second, with another fraction.
			putLocal(t, g, "a.jpg", "b", 0, 400*time.Millisecond)
			g.scan(t)
			g.fetch(t)
			g.read(t)
			g.wantPhotos(t, map[string]string{"a.jpg": "b"})
		})
	}
}

func TestChangeOverIntoASubfolderOfTheRoot(t *testing.T) {
	g := newGallery(t)
	readyForChangeOver(t, g)
	g.save(t, "cloud:a.jpg", "a", 0)
	g.save(t, "cloud:nested/b.jpg", "b", 1)
	putLocal(t, g, "sub/a.jpg", "a", 0, 0)
	putLocal(t, g, "sub/nested/b.jpg", "b", 1, 0)
	g.work(t)
	before := assetByFile(t, g)
	look, binding, err := g.sources.ChangeOver(t.Context(), g.session, g.nextcloud,
		source.ChangeOverInput{RootID: "photos", Path: "/sub"}, "change-over-sub")
	if err != nil {
		t.Fatalf("change over into /sub: %v (look %+v)", err, look)
	}
	if binding.RootPath != "/sub" {
		t.Fatalf("binding root path = %q", binding.RootPath)
	}
	g.work(t)
	g.wantPhotos(t, map[string]string{"sub/a.jpg": "a", "sub/nested/b.jpg": "b"})
	after := map[string]string{}
	rows, err := g.pool.Query(t.Context(), `SELECT file.name, asset.asset_id::text
		FROM carlina.source_objects AS file
		JOIN carlina.source_assets AS attached USING (source_object_id)
		JOIN carlina.assets AS asset ON asset.asset_id = attached.asset_id
		WHERE file.source_binding_id = $1::uuid AND file.state = 'active'`, g.nextcloud)
	if err != nil {
		t.Fatal(err)
	}
	var name, asset string
	if _, err := pgx.ForEachRow(rows, []any{&name, &asset}, func() error {
		after[name] = asset
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for file, photo := range before {
		name := filepath.Base(file)
		if after[name] != photo {
			t.Errorf("photo %s is now %s, want %s", name, after[name], photo)
		}
	}
	if count := number(t, g, `SELECT count(*) FROM carlina.source_folders WHERE source_binding_id = $1::uuid AND path NOT LIKE '/sub%'`, g.nextcloud); count != 0 {
		t.Fatal("a folder is still outside the chosen folder")
	}
}

func TestChangeOverChecksTheSessionAgain(t *testing.T) {
	g := newChanging(t)
	g.source = g.nextcloud
	readyForChangeOver(t, g.gallery)
	g.gallery.save(t, "cloud:a.jpg", "a", 0)
	putLocal(t, g.gallery, "a.jpg", "a", 0, 0)
	g.work(t)
	revoked := false
	g.before("WITH files AS (", func() {
		g.exec(t, `UPDATE carlina.sessions SET revoked_at = clock_timestamp(), revocation_reason = 'test' WHERE session_id = $1::uuid`, g.session.ID)
		revoked = true
	})
	look, binding, err := changeOverCall(t, g.gallery)
	g.before("", nil)
	if !revoked {
		t.Fatal("the change-over did not compare the folder")
	}
	if !errors.Is(err, source.ErrForbidden) || binding.ID != "" {
		t.Fatalf("change-over with the session ended meanwhile = %+v, %+v, %v", look, binding, err)
	}
	if count := number(t, g.gallery, `SELECT count(*) FROM carlina.source_bindings WHERE source_binding_id = $1::uuid
		AND kind = 'nextcloud_dav' AND state = 'active'`, g.nextcloud); count != 1 {
		t.Fatal("the change-over changed the source after the session ended")
	}
	if count := number(t, g.gallery, `SELECT count(*) FROM carlina.source_grants WHERE source_grant_id = $1::uuid
		AND state = 'active' AND changed_over_at IS NULL`, g.nextcloud); count != 1 {
		t.Fatal("the change-over changed the grant after the session ended")
	}
}
