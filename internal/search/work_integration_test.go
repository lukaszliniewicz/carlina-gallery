//go:build integration

package search

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/consents"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestAPhotoIsFoundAsSoonAsItsVectorExists(t *testing.T) {
	f := newSearchFixture(t, false)
	photos := f.missing(t, f.space, 0, 1)
	if picture, err := f.repository.Open(t.Context(), f.space, photos[0]); err != nil || picture.Bytes < 1 {
		t.Fatalf("picture = %+v, %v", picture, err)
	}
	for step, err := range f.steps(t, f.space, photos[0]) {
		if err != nil {
			t.Errorf("%s: %v", step, err)
		}
	}
	f.missing(t, f.space, 1)
	if models := f.models(t); models.SpaceID != f.space.ID || models.Progress != (Progress{Ready: 1, Waiting: 1}) {
		t.Fatalf("models = %+v", models)
	}
}

// Whatever changes after a photo has been listed, its picture is neither read
// nor sent, and no vector is stored. This holds at each of the three moments.
func TestNothingLeavesAfterAChange(t *testing.T) {
	type change struct {
		name     string
		photo    int
		external bool
		apply    func(t *testing.T, f *searchFixture)
		want     error
	}
	set := func(statement string, id func(*searchFixture) string) func(*testing.T, *searchFixture) {
		return func(t *testing.T, f *searchFixture) { f.exec(t, statement, id(f)) }
	}
	asset := func(number int) func(*searchFixture) string {
		return func(f *searchFixture) string { return f.AssetIDs[number] }
	}
	owner := func(f *searchFixture) string { return f.UserID }
	manager := func(f *searchFixture) string { return f.nextcloud.SourceOwnerID }
	provider := func(edit func(*ProviderDefinition)) func(*testing.T, *searchFixture) {
		return func(t *testing.T, f *searchFixture) {
			changed, definition := testProvider("first", f.space.External)
			edit(&changed)
			f.save(t, changed, definition)
		}
	}
	// The triggers ask for a request to delete the photo, or for a new scan.
	force := func(statement string, id func(*searchFixture) string) func(*testing.T, *searchFixture) {
		return func(t *testing.T, f *searchFixture) {
			testsupport.Change(t, f.pool, func(ctx context.Context, tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
					return err
				}
				_, err := tx.Exec(ctx, statement, id(f))
				return err
			})
		}
	}
	const trash = `UPDATE carlina.assets SET state = 'trashed', trashed_at = now() WHERE asset_id = $1::uuid`
	const demote = `UPDATE carlina.library_memberships SET role = 'viewer' WHERE user_id = $1::uuid`
	const disable = `UPDATE carlina.users SET state = 'disabled', disabled_at = now() WHERE user_id = $1::uuid`
	var changes []change
	for _, external := range []bool{false, true} {
		changes = append(changes,
			change{"uploaded photo in the trash", 0, external, force(trash, asset(0)), ErrNotPermitted},
			change{"photo of a source in the trash", 1, external, force(trash, asset(1)), ErrNotPermitted},
			change{"search switched off", 0, external, func(t *testing.T, f *searchFixture) {
				if err := f.repository.SetLibrary(t.Context(), f.actor(t, f.UserID), f.LibraryID, false); err != nil {
					t.Fatal(err)
				}
			}, ErrNotPermitted},
			change{"who switched search on is no longer a manager", 0, external, set(demote, owner), ErrNotPermitted},
			change{"who switched search on is disabled", 0, external, set(disable, owner), ErrNotPermitted},
			change{"folder withdrawn", 1, external, set(`UPDATE carlina.source_grants SET state = 'revoked', revoked_at = now() WHERE source_grant_id = $1::uuid`,
				func(f *searchFixture) string { return f.nextcloud.SourceGrantID }), ErrNotPermitted},
			change{"file is gone", 1, external, set(`UPDATE carlina.source_objects SET state = 'missing', missing_at = now() WHERE source_object_id = $1::uuid`,
				func(f *searchFixture) string { return f.nextcloud.SourceObjectID }), ErrNotPermitted},
			change{"folder left out of the library", 1, external, force(`UPDATE carlina.source_selection_decisions SET action = 'exclude' WHERE source_object_id = $1::uuid`,
				func(f *searchFixture) string { return f.nextcloud.SourceObjectID }), ErrNotPermitted},
			change{"photo detached from its source", 1, external, set(`DELETE FROM carlina.source_assets WHERE asset_id = $1::uuid`, asset(1)), ErrNotPermitted},
			change{"photo detached and attached again", 1, external, func(t *testing.T, f *searchFixture) {
				f.exec(t, `DELETE FROM carlina.source_assets WHERE asset_id = $1::uuid`, f.AssetIDs[1])
				f.exec(t, `INSERT INTO carlina.source_assets (source_object_id, source_grant_id, source_binding_id, connector_account_id, library_id, asset_id)
					VALUES ($1::uuid, $2::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid)`,
					f.nextcloud.SourceObjectID, f.nextcloud.SourceGrantID, f.nextcloud.ConnectorAccountID, f.LibraryID, f.AssetIDs[1])
			}, ErrNotPermitted},
			change{"other address or key", 0, external, provider(func(changed *ProviderDefinition) { changed.ConfigDigest = hexDigest("other") }), ErrProviderConfigChanged},
			change{"provider removed", 0, external, func(t *testing.T, f *searchFixture) { f.retire(t, "first") }, ErrProviderConfigChanged},
			change{"model given up", 0, external, func(t *testing.T, f *searchFixture) {
				f.exec(t, `UPDATE carlina.installation SET search_space_id = $1::uuid`, f.connect(t, "second", false).ID)
			}, ErrProviderConfigChanged},
		)
		for _, what := range []string{"source", "folders", "rules"} {
			changes = append(changes, change{what + " changed back and forth", 1, external,
				func(t *testing.T, f *searchFixture) { f.changeSource(t, what) }, ErrNotPermitted})
		}
	}
	changes = append(changes,
		change{"the provider is outside the house after all", 0, false,
			provider(func(changed *ProviderDefinition) { changed.RequiresDisclosure = true }), ErrProviderConfigChanged},
		change{"approval taken back", 0, true, func(t *testing.T, f *searchFixture) {
			if err := f.repository.Allow(t.Context(), f.actor(t, f.UserID), f.LibraryID, f.space.ID, false, []string{}); err != nil {
				t.Fatal(err)
			}
		}, ErrNotPermitted},
		change{"who allowed the source is disabled", 1, true, set(disable, manager), ErrNotPermitted},
		change{"who allowed the source only looks now", 1, true, set(demote, manager), ErrNotPermitted},
		// The manager was the last one who allowed the uploaded photos as well.
		change{"who allowed the uploaded photos is no longer a manager", 0, true, set(`
			UPDATE carlina.library_memberships SET role = 'contributor' WHERE user_id = $1::uuid`, manager), ErrNotPermitted},
	)
	for _, change := range changes {
		name := change.name + " at home"
		if change.external {
			name = change.name + " outside"
		}
		t.Run(name, func(t *testing.T) {
			f := newSearchFixture(t, change.external)
			if change.external {
				f.allow(t, f.space)
			}
			photo := f.missing(t, f.space, 0, 1)[change.photo]
			change.apply(t, f)
			for step, err := range f.steps(t, f.space, photo) {
				if !errors.Is(err, change.want) {
					t.Errorf("%s: %v, want %v", step, err, change.want)
				}
			}
			if stored := f.vectors(t, f.space); stored != 0 {
				t.Errorf("%d vectors were stored", stored)
			}
		})
	}
}

// A result that arrives in the middle of a change waits for the change, and is
// then refused.
// somebodyWaits returns as soon as somebody waits for the end of the transaction.
func (f *searchFixture) somebodyWaits(t *testing.T, tx pgx.Tx) {
	t.Helper()
	var changing uint32
	if err := tx.QueryRow(t.Context(), `SELECT pg_backend_pid()`).Scan(&changing); err != nil {
		t.Fatal(err)
	}
	for waiting, deadline := false, time.Now().Add(5*time.Second); !waiting; time.Sleep(10 * time.Millisecond) {
		if err := f.pool.QueryRow(t.Context(), `
			SELECT EXISTS (SELECT FROM pg_stat_activity WHERE $1::integer = ANY(pg_blocking_pids(pid)))`, changing).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatal("nobody waits for the change")
		}
	}
}

func TestAResultWaitsForAChange(t *testing.T) {
	for name, change := range map[string]struct {
		apply func(t *testing.T, f *searchFixture, tx pgx.Tx) error
		want  error
	}{
		"of the provider": {func(t *testing.T, f *searchFixture, tx pgx.Tx) error {
			provider, definition := testProvider("first", false)
			provider.ConfigDigest = hexDigest("other")
			return f.repository.SaveProviderTx(t.Context(), tx, provider, []SpaceDefinition{definition})
		}, ErrProviderConfigChanged},
		"of the rules for search": {func(t *testing.T, f *searchFixture, tx pgx.Tx) error {
			return f.changeSourceTx(t.Context(), tx, "rules")
		}, ErrNotPermitted},
		"of the source": {func(t *testing.T, f *searchFixture, tx pgx.Tx) error {
			return f.changeSourceTx(t.Context(), tx, "source")
		}, ErrNotPermitted},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSearchFixture(t, false)
			photo := f.missing(t, f.space, 0, 1)[1]
			tx, err := f.pool.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(t.Context()) //nolint:errcheck
			if err := change.apply(t, f, tx); err != nil {
				t.Fatal(err)
			}
			stored := make(chan error, 1)
			go func() { stored <- f.repository.Store(t.Context(), f.space, photo, testVector(f.space)) }()
			f.somebodyWaits(t, tx)
			if err := tx.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := <-stored; !errors.Is(err, change.want) {
				t.Fatalf("the result ended with %v, want %v", err, change.want)
			}
			if stored := f.vectors(t, f.space); stored != 0 {
				t.Fatalf("%d vectors were stored", stored)
			}
		})
	}
}

func TestAnExternalModelGetsOnlyWhatWasAllowed(t *testing.T) {
	f := newSearchFixture(t, true)
	owner, manager := f.actor(t, f.UserID), f.actor(t, f.nextcloud.SourceOwnerID)
	allow := func(actor Actor, uploaded bool, sources ...string) error {
		return f.repository.Allow(t.Context(), actor, f.LibraryID, f.space.ID, uploaded, append([]string{}, sources...))
	}
	approvals := func(viewer string) []consents.Approval {
		t.Helper()
		status, err := f.repository.Library(t.Context(), viewer, f.LibraryID)
		if err != nil || len(status.Models) != 1 || !status.Models[0].External {
			t.Fatalf("status = %+v, %v", status, err)
		}
		return status.Models[0].Approvals
	}
	f.missing(t, f.space)

	// Nobody can allow what belongs to somebody else.
	admin := f.member(t, "admin", "")
	f.exec(t, `UPDATE carlina.users SET system_role = 'admin' WHERE user_id = $1::uuid`, admin)
	for name, err := range map[string]error{
		"an administrator who is no member":       allow(f.actor(t, admin), true),
		"a contributor":                           allow(f.actor(t, f.member(t, "contributor", "contributor")), true),
		"the owner, for somebody's Nextcloud":     allow(owner, true, f.nextcloud.SourceGrantID),
		"the owner, for an unknown source":        allow(owner, true, "00000000-0000-4000-8000-000000000001"),
		"the manager, for a folder on the server": allow(manager, false, f.localFolder(t)),
	} {
		if !errors.Is(err, ErrForbidden) {
			t.Errorf("%s: %v, want ErrForbidden", name, err)
		}
	}
	f.missing(t, f.space)

	if err := allow(owner, true, f.localFolder(t)); err != nil {
		t.Fatal(err)
	}
	f.missing(t, f.space, 0)
	if err := allow(manager, true, f.nextcloud.SourceGrantID); err != nil {
		t.Fatal(err)
	}
	f.missing(t, f.space, 0, 1)
	want := []consents.Approval{{Allowed: true, Yours: true}, {SourceID: f.nextcloud.SourceGrantID, Allowed: true, Yours: true}, {SourceID: f.localFolder(t), Allowed: true}}
	if got := approvals(manager.UserID); !slices.Equal(got, want) {
		t.Fatalf("approvals = %+v, want %+v", got, want)
	}

	// A change of the folders takes only this source out, until its owner has
	// looked at it.
	f.changeSource(t, "folders")
	f.missing(t, f.space, 0)
	if got := approvals(owner.UserID); got[1].Allowed || !got[1].Outdated || got[1].Yours {
		t.Fatalf("approvals after a change of the folders = %+v", got)
	}
	if err := allow(manager, true, f.nextcloud.SourceGrantID); err != nil {
		t.Fatal(err)
	}
	f.missing(t, f.space, 0, 1)

	// The approval was for the former address.
	provider, definition := testProvider("first", true)
	provider.ConfigDigest = hexDigest("other")
	f.save(t, provider, definition)
	f.space.ProviderConfigDigest = provider.ConfigDigest
	f.missing(t, f.space)
	for _, approval := range approvals(owner.UserID) {
		if approval.Allowed || !approval.Outdated {
			t.Errorf("approval for another address = %+v", approval)
		}
	}
}

// localFolder is a source on the server without photos.
// Somebody who may only add photos to a library decides about their own Nextcloud, as
// nobody else can. The rest of the library, and its searches, are not theirs to give.
func TestWhoAddsPhotosDecidesAboutTheirNextcloud(t *testing.T) {
	f := newSearchFixture(t, true)
	owner, folder := f.nextcloud.SourceOwnerID, f.nextcloud.SourceGrantID
	f.exec(t, `UPDATE carlina.library_memberships SET role = 'contributor' WHERE user_id = $1::uuid`, owner)
	service := consents.New(f.pool)
	give := func(uploaded bool, folders ...string) error {
		return service.Give(t.Context(), consents.Actor{UserID: owner, SessionID: f.actor(t, owner).SessionID}, f.LibraryID, "first", uploaded, append([]string{}, folders...))
	}
	asked := func(want ...consents.Approval) {
		t.Helper()
		providers, err := service.Library(t.Context(), owner, f.LibraryID, []string{})
		if err != nil || len(want) != len(providers) || len(want) != 0 && !slices.Equal(providers[0].Approvals, want) {
			t.Fatalf("asked about %+v, %v, want %+v", providers, err, want)
		}
	}
	asked(consents.Approval{SourceID: folder, Yours: true})
	if err := give(true, folder); !errors.Is(err, consents.ErrForbidden) {
		t.Fatalf("they gave the photos of others: %v", err)
	}
	if err := give(false, folder); err != nil {
		t.Fatal(err)
	}
	f.missing(t, f.space, 1)
	asked(consents.Approval{SourceID: folder, Allowed: true, Yours: true})
	if models := f.models(t); models.Progress != (Progress{Waiting: 1}) {
		t.Fatalf("models = %+v", models)
	}

	// The owner answers for the rest, and neither of them changes the answer of the other.
	if err := f.repository.Allow(t.Context(), f.actor(t, f.UserID), f.LibraryID, f.space.ID, true, []string{}); err != nil {
		t.Fatal(err)
	}
	f.missing(t, f.space, 0, 1)
	if err := give(false); err != nil {
		t.Fatal(err)
	}
	f.missing(t, f.space, 0)

	// A session that ends while the request is on the way decides nothing.
	f.exec(t, `UPDATE carlina.sessions SET revoked_at = now(), revocation_reason = 'test' WHERE user_id = $1::uuid`, owner)
	if err := give(false, folder); !errors.Is(err, access.ErrSignedOut) {
		t.Errorf("after signing out: %v", err)
	}
	if err := f.repository.SetLibrary(t.Context(), f.actor(t, owner), f.LibraryID, false); !errors.Is(err, access.ErrSignedOut) {
		t.Errorf("search switched after signing out: %v", err)
	}
	f.missing(t, f.space, 0)

	// A library without search has no question to ask.
	if err := f.repository.SetLibrary(t.Context(), f.actor(t, f.UserID), f.LibraryID, false); err != nil {
		t.Fatal(err)
	}
	asked()
}

func (f *searchFixture) localFolder(t *testing.T) string {
	t.Helper()
	var sourceID string
	err := f.pool.QueryRow(t.Context(), `SELECT source_binding_id::text FROM carlina.source_bindings WHERE kind = 'local_readonly'`).Scan(&sourceID)
	if err == nil {
		return sourceID
	}
	f.in(t, func(tx pgx.Tx) error {
		var policyID string
		if err := tx.QueryRow(t.Context(), `
			INSERT INTO carlina.source_bindings (library_id, kind, root_reference, local_root_path, active_policy_id, created_by, provenance)
			VALUES ($1::uuid, 'local_readonly', 'folder', '/photos', gen_random_uuid(), $2::uuid, 'test')
			RETURNING source_binding_id::text, active_policy_id::text`, f.LibraryID, f.UserID).Scan(&sourceID, &policyID); err != nil {
			return err
		}
		if _, err := tx.Exec(t.Context(), `
			INSERT INTO carlina.source_selection_policies (policy_id, source_binding_id, version, name, default_action, case_mode, definition_digest, created_by)
			VALUES ($1::uuid, $2::uuid, 1, 'Everything', 'include', 'sensitive', $3, $4::uuid)`, policyID, sourceID, strings.Repeat("a", 64), f.UserID); err != nil {
			return err
		}
		_, err := tx.Exec(t.Context(), `
			INSERT INTO carlina.source_selection_activations (source_binding_id, new_policy_id, generation, activated_by, request_id)
			VALUES ($1::uuid, $2::uuid, 1, $3::uuid, 'test')`, sourceID, policyID, f.UserID)
		return err
	})
	return sourceID
}

func TestTheRulesOfASourceLeavePhotosOut(t *testing.T) {
	f := newSearchFixture(t, false)
	rules := func(action source.SelectionAction, listed ...source.SelectionRule) {
		t.Helper()
		f.in(t, func(tx pgx.Tx) error {
			return f.setRulesTx(t.Context(), tx, &source.SelectionDefinition{Name: "Search", DefaultAction: action, CaseMode: source.SelectionCaseSensitive, Rules: append([]source.SelectionRule{}, listed...)})
		})
	}
	rules(source.SelectionExclude)
	photo := f.missing(t, f.space, 0, 1)[1]
	for step, err := range f.steps(t, f.space, photo) {
		if !errors.Is(err, ErrNotPermitted) {
			t.Errorf("%s: %v, want ErrNotPermitted", step, err)
		}
	}
	// It is not looked at again, and nobody waits for it.
	f.missing(t, f.space, 0)
	if models := f.models(t); models.Progress != (Progress{Waiting: 1}) {
		t.Fatalf("models = %+v", models)
	}
	// Other rules, or another folder, and it gets a new chance.
	rules(source.SelectionInclude)
	photo = f.missing(t, f.space, 0, 1)[1]
	if err := f.repository.Store(t.Context(), f.space, photo, testVector(f.space)); err != nil {
		t.Fatal(err)
	}
	// A vector stays when the rules change later.
	rules(source.SelectionExclude)
	f.missing(t, f.space, 0)
	if stored := f.vectors(t, f.space); stored != 1 {
		t.Fatalf("%d vectors after a change of the rules, want 1", stored)
	}
}

func TestAFailedPhotoGetsAFewMoreChances(t *testing.T) {
	f := newSearchFixture(t, false)
	photo := f.missing(t, f.space, 0, 1)[0]
	fail := func(again bool) {
		t.Helper()
		if err := f.repository.Fail(t.Context(), f.space, photo, "embedding.provider_timeout", again); err != nil {
			t.Fatal(err)
		}
	}
	later := func() { f.exec(t, `UPDATE carlina.photo_vectors SET retry_at = now() WHERE retry_at IS NOT NULL`) }
	for attempt := 1; attempt < maximumAttempts; attempt++ {
		fail(true)
		f.missing(t, f.space, 1)
		if progress := f.models(t).Progress; progress != (Progress{Waiting: 2}) {
			t.Fatalf("after attempt %d: %+v", attempt, progress)
		}
		later()
		f.missing(t, f.space, 0, 1)
	}
	// It counts as failed now. As the model may only have been switched off, it is
	// still tried from time to time.
	for range 2 {
		fail(true)
		f.missing(t, f.space, 1)
		if progress := f.models(t).Progress; progress != (Progress{Waiting: 1, Failed: 1}) {
			t.Fatalf("after many attempts: %+v", progress)
		}
		var pause time.Duration
		if err := f.pool.QueryRow(t.Context(), `SELECT max(retry_at) - now() FROM carlina.photo_vectors`).Scan(&pause); err != nil || pause > 4*time.Hour {
			t.Fatalf("the next attempt is in %s, %v", pause, err)
		}
		later()
		f.missing(t, f.space, 0, 1)
	}
	// This is about the photo itself, so only a person has it tried again.
	fail(false)
	later()
	f.missing(t, f.space, 1)
	if err := f.repository.RetryFailed(t.Context(), f.actor(t, f.UserID), f.LibraryID); err != nil {
		t.Fatal(err)
	}
	f.missing(t, f.space, 0, 1)
	fail(false)
	later()
	f.missing(t, f.space, 1)
	// A result that comes after all counts.
	if err := f.repository.Store(t.Context(), f.space, photo, testVector(f.space)); err != nil {
		t.Fatal(err)
	}
	if progress := f.models(t).Progress; progress != (Progress{Ready: 1, Waiting: 1}) {
		t.Fatalf("after a late result: %+v", progress)
	}
	fail(false)
	if stored := f.vectors(t, f.space); stored != 1 {
		t.Fatal("a failure removed a vector")
	}
}

// What a model says after a change of its provider or of the photo is about something
// that no longer exists. It must not keep the photo from the model as it is now.
func TestALateFailureCountsForNothing(t *testing.T) {
	for name, change := range map[string]func(*testing.T, *searchFixture){
		"of the provider": func(t *testing.T, f *searchFixture) {
			provider, definition := testProvider("first", false)
			provider.ConfigDigest = hexDigest("other")
			f.save(t, provider, definition)
		},
		"of the source": func(t *testing.T, f *searchFixture) { f.changeSource(t, "source") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newSearchFixture(t, false)
			photo := f.missing(t, f.space, 0, 1)[1]
			change(t, f)
			if err := f.repository.Fail(t.Context(), f.space, photo, "embedding.provider_request_rejected", false); err != nil {
				t.Fatal(err)
			}
			f.missing(t, f.space, 0, 1)
		})
	}
}

// A photo that nobody can see at the moment must not keep the others waiting, nor
// a change of the model.
func TestAHiddenPhotoHoldsNothingUp(t *testing.T) {
	f := newSearchFixture(t, false)
	// A first import begins with the newest photos, so what comes in last is the oldest.
	f.exec(t, `UPDATE carlina.assets SET created_at = now() + interval '1 minute' WHERE asset_id = $1::uuid`, f.AssetIDs[0])
	f.exec(t, `UPDATE carlina.asset_revisions SET captured_local = CASE WHEN asset_id = $1::uuid THEN timestamp '2010-01-01' ELSE '2020-01-01' END`, f.AssetIDs[0])
	if photos, err := f.repository.Missing(t.Context(), f.space, 1); err != nil || len(photos) != 1 || photos[0].AssetID != f.AssetIDs[1] {
		t.Fatalf("the newest photo is not the first one: %+v, %v", photos, err)
	}
	f.exec(t, `UPDATE carlina.source_objects SET state = 'missing', missing_at = now()`)
	photos, err := f.repository.Missing(t.Context(), f.space, 1)
	if err != nil || len(photos) != 1 || photos[0].AssetID != f.AssetIDs[0] {
		t.Fatalf("photos = %+v, %v", photos, err)
	}
	if progress := f.models(t).Progress; progress != (Progress{Waiting: 1}) {
		t.Fatalf("progress = %+v", progress)
	}
	second := f.connect(t, "second", false)
	f.choose(t, second)
	f.fill(t, second)
	f.finish(t, true)
	f.exec(t, `UPDATE carlina.source_objects SET state = 'active', missing_at = NULL`)
	f.missing(t, second, 1)
}

func TestOnlyOneWorkerIsAtIt(t *testing.T) {
	f := newSearchFixture(t, false)
	ran := []string{}
	for range 2 {
		if err := f.repository.Alone(t.Context(), func(ctx context.Context) error {
			ran = append(ran, "first")
			return f.repository.Alone(ctx, func(context.Context) error {
				ran = append(ran, "second")
				return nil
			})
		}); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(ran, []string{"first", "first"}) {
		t.Fatalf("ran %v", ran)
	}
}

func TestLibrarySettings(t *testing.T) {
	f := newSearchFixture(t, false)
	viewer := f.member(t, "viewer", "viewer")
	if _, err := f.repository.Library(t.Context(), viewer, f.LibraryID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("a viewer reads the settings: %v", err)
	}
	if err := f.repository.SetLibrary(t.Context(), f.actor(t, viewer), f.LibraryID, false); !errors.Is(err, ErrForbidden) {
		t.Fatalf("a viewer changes the settings: %v", err)
	}
	f.exec(t, `UPDATE carlina.library_memberships SET role = 'viewer' WHERE user_id = $1::uuid`, f.UserID)
	manager := f.nextcloud.SourceOwnerID
	status, err := f.repository.Library(t.Context(), manager, f.LibraryID)
	if err != nil || !status.Enabled || !status.Paused {
		t.Fatalf("status after the owner left = %+v, %v", status, err)
	}
	if err := f.repository.SetLibrary(t.Context(), f.actor(t, manager), f.LibraryID, true); err != nil {
		t.Fatal(err)
	}
	status, err = f.repository.Library(t.Context(), manager, f.LibraryID)
	if err != nil || !status.Enabled || status.Paused || len(status.Models) != 1 ||
		status.Models[0].Name != "The first" || !status.Models[0].Works || status.Models[0].Progress != (Progress{Waiting: 2}) {
		t.Fatalf("status = %+v, %v", status, err)
	}
	f.missing(t, f.space, 0, 1)
}
