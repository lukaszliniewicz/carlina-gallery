//go:build integration && linux

package source_test

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/announce"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

func wantFolderProblem(t *testing.T, err error, reason string) {
	t.Helper()
	var problem *announce.Problem
	if !errors.As(err, &problem) || problem.Reason != reason {
		t.Fatalf("error = %v, want reason %s", err, reason)
	}
}

func readyLocalSource(t *testing.T, g *gallery) {
	t.Helper()
	if _, err := g.sources.SetMayChange(t.Context(), g.session, g.server, true, "test"); err != nil {
		t.Fatal(err)
	}
}

func TestChoosingTheNextcloudFolderThatShowsTheSameFiles(t *testing.T) {
	g := newGallery(t)
	g.save(t, "a.jpg", "a", 0)
	g.save(t, "cloud:a.jpg", "a", 0)
	g.scan(t)
	readyLocalSource(t, g)
	g.cloud.Requests()

	binding, err := g.sources.SetNextcloudFolder(t.Context(), g.session, g.server, g.account, cloudFolder, "test")
	if err != nil {
		t.Fatal(err)
	}
	folder := binding.NextcloudFolder
	if folder == nil || folder.ConnectorAccountID != g.account || folder.Account != "person" ||
		folder.Path != cloudFolder || folder.WorkedAt != nil || folder.Problem != "" {
		t.Fatalf("nextcloud_folder = %+v", folder)
	}
	if count := number(t, g, `SELECT count(*) FROM carlina.change_listeners WHERE source_binding_id = $1::uuid`, g.server); count != 1 {
		t.Fatalf("listeners = %d, want 1", count)
	}

	manager := g.person(t, "manager", "admin", "owner")
	helper := g.person(t, "helper", "admin", "contributor")
	owner := g.person(t, "owner", "user", "owner")
	for name, session := range map[string]identity.Session{"manager": manager, "helper": helper, "owner": owner} {
		bindings, err := g.sources.ListBindings(t.Context(), session)
		if err != nil {
			t.Fatal(err)
		}
		var found *source.NextcloudFolder
		for _, one := range bindings {
			if one.ID == g.server {
				found = one.NextcloudFolder
			}
		}
		want := name == "manager"
		if (found != nil) != want {
			t.Errorf("%s sees nextcloud_folder = %+v, want %t", name, found, want)
		}
	}

	if err := g.sources.ClearNextcloudFolder(t.Context(), g.session, g.server, "test"); err != nil {
		t.Fatal(err)
	}
	bindings, err := g.sources.ListBindings(t.Context(), g.session)
	if err != nil {
		t.Fatal(err)
	}
	for _, one := range bindings {
		if one.ID == g.server && one.NextcloudFolder != nil {
			t.Fatalf("after clearing, nextcloud_folder = %+v", one.NextcloudFolder)
		}
	}
	if err := g.sources.ClearNextcloudFolder(t.Context(), g.session, g.server, "test"); err != nil {
		t.Fatalf("clearing again: %v", err)
	}
}

func TestChoosingANextcloudFolderNeedsWhatTheGalleryKnows(t *testing.T) {
	g := newGallery(t)
	readyLocalSource(t, g)
	g.cloud.Requests()
	_, err := g.sources.SetNextcloudFolder(t.Context(), g.session, g.server, g.account, cloudFolder, "test")
	wantFolderProblem(t, err, source.NextcloudFolderNothingToCompare)
	if len(g.cloud.Requests()) != 0 || number(t, g, `SELECT count(*) FROM carlina.change_listeners`) != 0 {
		t.Fatal("Nextcloud was asked, or a listener was saved, without a file to compare")
	}
}

func TestChoosingANextcloudFolderLeavesOutWhatIsAbsent(t *testing.T) {
	g := newGallery(t)
	g.save(t, "a.jpg", "a", 0)
	g.scan(t)
	readyLocalSource(t, g)
	g.exec(t, `UPDATE carlina.source_objects SET absent_since = clock_timestamp() WHERE source_binding_id = $1::uuid`, g.server)
	_, err := g.sources.SetNextcloudFolder(t.Context(), g.session, g.server, g.account, cloudFolder, "test")
	wantFolderProblem(t, err, source.NextcloudFolderNothingToCompare)
}

func TestChoosingANextcloudFolderNeedsTheSameFiles(t *testing.T) {
	for name, change := range map[string]func(g *gallery){
		"other size":     func(g *gallery) { g.save(t, "cloud:a.jpg", "other", 0) },
		"other time":     func(g *gallery) { g.save(t, "cloud:a.jpg", "a", 1) },
		"missing file":   func(g *gallery) { g.cloud.Remove(cloudFolder + "/a.jpg") },
		"missing folder": func(g *gallery) {},
		"not permitted": func(g *gallery) {
			g.cloud.Fault = func(request, path string) error {
				if request == "stat" && strings.HasPrefix(path, cloudFolder) {
					return nextcloud.ErrDAVForbidden
				}
				return nil
			}
		},
		"password refused": func(g *gallery) {
			g.cloud.Fault = func(request, path string) error {
				if request == "stat" && strings.HasPrefix(path, cloudFolder) {
					return nextcloud.ErrUnauthorized
				}
				return nil
			}
		},
		"no answer": func(g *gallery) {
			g.cloud.Fault = func(request, path string) error {
				if request == "stat" && strings.HasPrefix(path, cloudFolder) {
					return errors.New("connection refused")
				}
				return nil
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGallery(t)
			g.save(t, "a.jpg", "a", 0)
			g.save(t, "cloud:a.jpg", "a", 0)
			g.scan(t)
			readyLocalSource(t, g)
			folder := cloudFolder
			if name != "missing folder" {
				change(g)
			} else {
				folder = "/Elsewhere"
			}
			_, err := g.sources.SetNextcloudFolder(t.Context(), g.session, g.server, g.account, folder, "test")
			reason := source.NextcloudFolderNotTheSame
			switch name {
			case "missing folder":
				reason = announce.FolderMissing
			case "not permitted":
				reason = announce.NotPermitted
			case "password refused":
				reason = announce.PasswordRefused
			case "no answer":
				reason = announce.Unreachable
			}
			wantFolderProblem(t, err, reason)
			if number(t, g, `SELECT count(*) FROM carlina.change_listeners`) != 0 {
				t.Fatal("a listener was saved although the check failed")
			}
		})
	}
}

func TestChoosingANextcloudFolderNeedsARightToChangeIt(t *testing.T) {
	g := newGallery(t)
	g.save(t, "a.jpg", "a", 0)
	g.save(t, "cloud:a.jpg", "a", 0)
	g.scan(t)
	g.cloud.Requests()
	_, err := g.sources.SetNextcloudFolder(t.Context(), g.session, g.server, g.account, cloudFolder, "test")
	wantFolderProblem(t, err, source.NextcloudFolderMayNotChange)
	readyLocalSource(t, g)

	other := g.person(t, "other-admin", "admin", "owner")
	if _, err := g.sources.SetNextcloudFolder(t.Context(), other, g.server, g.account, cloudFolder, "test"); !errors.Is(err, source.ErrForbidden) {
		t.Fatalf("another person with this account: %v", err)
	}
	if len(g.cloud.Requests()) != 0 || number(t, g, `SELECT count(*) FROM carlina.change_listeners`) != 0 {
		t.Fatal("another account was used or a listener saved")
	}
	if _, err := g.sources.SetNextcloudFolder(t.Context(), g.session, g.server, g.account, cloudFolder, "test"); err != nil {
		t.Fatal(err)
	}

	helper := g.person(t, "helper", "admin", "contributor")
	if _, err := g.sources.SetNextcloudFolder(t.Context(), helper, g.server, g.account, cloudFolder, "test"); !errors.Is(err, source.ErrForbidden) {
		t.Fatalf("somebody who may not decide may_change: %v", err)
	}
	if _, err := g.sources.SetNextcloudFolder(t.Context(), g.session, g.nextcloud, g.account, cloudFolder, "test"); !errors.Is(err, source.ErrInvalidInput) {
		t.Fatalf("a folder in Nextcloud: %v", err)
	}
}

func TestChoosingANextcloudFolderComparesSeconds(t *testing.T) {
	g := newGallery(t)
	g.save(t, "a.jpg", "a", 0)
	local := g.folder + "/a.jpg"
	at := photoTime.Add(250 * time.Millisecond)
	if err := setTimes(local, at); err != nil {
		t.Fatal(err)
	}
	g.save(t, "cloud:a.jpg", "a", 0)
	g.scan(t)
	readyLocalSource(t, g)
	if _, err := g.sources.SetNextcloudFolder(t.Context(), g.session, g.server, g.account, cloudFolder, "test"); err != nil {
		t.Fatalf("times in the same second: %v", err)
	}
}

func TestTurningOffChangesAndDisconnectingStopTelling(t *testing.T) {
	g := newGallery(t)
	g.save(t, "a.jpg", "a", 0)
	g.save(t, "cloud:a.jpg", "a", 0)
	g.scan(t)
	readyLocalSource(t, g)
	if _, err := g.sources.SetNextcloudFolder(t.Context(), g.session, g.server, g.account, cloudFolder, "test"); err != nil {
		t.Fatal(err)
	}
	var listener string
	if err := g.pool.QueryRow(t.Context(), `SELECT listener_id::text FROM carlina.change_listeners WHERE source_binding_id = $1::uuid`, g.server).Scan(&listener); err != nil {
		t.Fatal(err)
	}
	g.exec(t, `INSERT INTO carlina.unheard_changes (listener_id, source_binding_id, root_reference, from_path, is_folder) VALUES ($1::uuid, $2::uuid, 'photos', '/a.jpg', FALSE)`, listener, g.server)
	var hook string
	if err := g.pool.QueryRow(t.Context(), `
		INSERT INTO carlina.change_listeners (secret_nonce, secret_ciphertext)
		VALUES (decode('00', 'hex'), decode('00', 'hex')) RETURNING listener_id::text`).Scan(&hook); err != nil {
		t.Fatal(err)
	}
	g.exec(t, `INSERT INTO carlina.unheard_changes (listener_id, source_binding_id, root_reference, from_path, is_folder) VALUES ($1::uuid, $2::uuid, 'photos', '/a.jpg', FALSE)`, hook, g.server)
	if _, err := g.sources.SetMayChange(t.Context(), g.session, g.server, false, "test"); err != nil {
		t.Fatal(err)
	}
	if number(t, g, `SELECT count(*) FROM carlina.change_listeners WHERE source_binding_id = $1::uuid`, g.server) != 0 ||
		number(t, g, `SELECT count(*) FROM carlina.change_listeners WHERE source_binding_id IS NULL`) != 1 ||
		number(t, g, `SELECT count(*) FROM carlina.unheard_changes`) != 0 {
		t.Fatal("turning off may_change left a listener or waiting changes")
	}

	// Disconnecting the account stops it as well.
	readyLocalSource(t, g)
	if _, err := g.sources.SetNextcloudFolder(t.Context(), g.session, g.server, g.account, cloudFolder, "test"); err != nil {
		t.Fatal(err)
	}
	if err := g.pool.QueryRow(t.Context(), `SELECT listener_id::text FROM carlina.change_listeners WHERE source_binding_id = $1::uuid`, g.server).Scan(&listener); err != nil {
		t.Fatal(err)
	}
	g.exec(t, `INSERT INTO carlina.unheard_changes (listener_id, source_binding_id, root_reference, from_path, is_folder) VALUES ($1::uuid, $2::uuid, 'photos', '/a.jpg', FALSE)`, listener, g.server)
	if err := g.people.RevokeNextcloudConnector(t.Context(), g.session, g.account, "test"); err != nil {
		t.Fatal(err)
	}
	if number(t, g, `SELECT count(*) FROM carlina.change_listeners WHERE source_binding_id = $1::uuid`, g.server) != 0 ||
		number(t, g, `SELECT count(*) FROM carlina.unheard_changes`) != 0 {
		t.Fatal("disconnecting the account left a listener or waiting changes")
	}
}

func TestRemovingASourceStopsTelling(t *testing.T) {
	g := newGallery(t)
	g.save(t, "a.jpg", "a", 0)
	g.save(t, "cloud:a.jpg", "a", 0)
	g.scan(t)
	readyLocalSource(t, g)
	if _, err := g.sources.SetNextcloudFolder(t.Context(), g.session, g.server, g.account, cloudFolder, "test"); err != nil {
		t.Fatal(err)
	}
	var listener string
	if err := g.pool.QueryRow(t.Context(), `SELECT listener_id::text FROM carlina.change_listeners WHERE source_binding_id = $1::uuid`, g.server).Scan(&listener); err != nil {
		t.Fatal(err)
	}
	g.exec(t, `INSERT INTO carlina.unheard_changes (listener_id, source_binding_id, root_reference, from_path, is_folder) VALUES ($1::uuid, $2::uuid, 'photos', '/a.jpg', FALSE)`, listener, g.server)
	var hook string
	if err := g.pool.QueryRow(t.Context(), `
		INSERT INTO carlina.change_listeners (secret_nonce, secret_ciphertext)
		VALUES (decode('00', 'hex'), decode('00', 'hex')) RETURNING listener_id::text`).Scan(&hook); err != nil {
		t.Fatal(err)
	}
	g.exec(t, `INSERT INTO carlina.unheard_changes (listener_id, source_binding_id, root_reference, from_path, is_folder) VALUES ($1::uuid, $2::uuid, 'photos', '/a.jpg', FALSE)`, hook, g.server)
	if err := g.sources.RevokeBinding(t.Context(), g.session, g.server, "test"); err != nil {
		t.Fatal(err)
	}
	if number(t, g, `SELECT count(*) FROM carlina.change_listeners WHERE source_binding_id = $1::uuid`, g.server) != 0 ||
		number(t, g, `SELECT count(*) FROM carlina.unheard_changes`) != 0 {
		t.Fatal("removing the source left a listener or waiting changes")
	}
}

func setTimes(path string, at time.Time) error {
	return os.Chtimes(path, at, at)
}
