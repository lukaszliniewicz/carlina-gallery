//go:build integration && linux

package source_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

func setDiskCopy(t *testing.T, g *gallery, session identity.Session, rootID, path string, onlyLook bool) (source.ChangeOverLook, source.Binding, error) {
	t.Helper()
	return g.sources.SetDiskCopy(t.Context(), session, g.nextcloud,
		source.DiskCopyInput{RootID: rootID, Path: path, OnlyLook: onlyLook}, "disk-copy")
}

func clearDiskCopy(t *testing.T, g *gallery, session identity.Session) (source.Binding, error) {
	t.Helper()
	return g.sources.ClearDiskCopy(t.Context(), session, g.nextcloud, "disk-copy-clear")
}

func diskCopyInDB(t *testing.T, g *gallery, sourceID string) (string, string) {
	t.Helper()
	var root, path string
	if err := g.pool.QueryRow(t.Context(), `
		SELECT COALESCE(disk_root_reference, ''), COALESCE(disk_path, '')
		FROM carlina.source_bindings WHERE source_binding_id = $1::uuid`, sourceID).Scan(&root, &path); err != nil {
		t.Fatal(err)
	}
	return root, path
}

// cloudFileWithDiskCopy leaves one photo in Nextcloud and the same file on the
// server, with a disk copy that points at it.
func cloudFileWithDiskCopy(t *testing.T, g *gallery) source.Binding {
	t.Helper()
	readyForChangeOver(t, g)
	g.save(t, "cloud:a.jpg", "cloud", 0)
	putLocal(t, g, "a.jpg", "disks", 0, 0)
	g.scan(t)
	_, binding, err := setDiskCopy(t, g, g.session, "photos", "/", false)
	if err != nil {
		t.Fatalf("set disk copy: %v", err)
	}
	return binding
}

func TestDiskCopyReadsImportsAndOriginalsFromTheDisk(t *testing.T) {
	g := newGallery(t)
	binding := cloudFileWithDiskCopy(t, g)
	if binding.DiskCopy == nil || binding.DiskCopy.RootLabel != "Photos" || binding.DiskCopy.Path != "/" {
		t.Fatalf("disk_copy = %+v", binding.DiskCopy)
	}
	photo := g.photoIn(t, g.nextcloud)
	var etag string
	var modified time.Time
	if err := g.pool.QueryRow(t.Context(), `
		SELECT COALESCE(etag, ''), modified_at FROM carlina.source_objects
		WHERE source_object_id = $1::uuid`, photo).Scan(&etag, &modified); err != nil {
		t.Fatal(err)
	}
	g.cloud.Requests()

	content, original, err := g.open(t, g.session, g.nextcloud, photo, source.OriginalRequest{})
	if err != nil || content != jpegHeader+"disks" {
		t.Fatalf("the original = %q, %+v, %v", content, original, err)
	}
	if original.ETag != etag || original.Name != "a.jpg" || original.MediaType != "image/jpeg" ||
		original.StatusCode != http.StatusOK || original.TotalLength != int64(len(jpegHeader+"disks")) ||
		original.ModifiedAt == nil || !original.ModifiedAt.UTC().Truncate(time.Second).Equal(modified.UTC().Truncate(time.Second)) {
		t.Fatalf("the original answer = %+v, want ETag %q and time %v", original, etag, modified)
	}
	if requests := g.cloud.Requests(); len(requests) != 0 {
		t.Fatalf("opening an original asked Nextcloud for %v", requests)
	}

	content, original, err = g.open(t, g.session, g.nextcloud, photo, source.OriginalRequest{Range: "bytes=4-8"})
	if err != nil || content != "disks" || original.StatusCode != http.StatusPartialContent ||
		original.ContentRange != "bytes 4-8/9" || original.ETag != etag {
		t.Fatalf("a part of the original = %q, %+v, %v", content, original, err)
	}
	if requests := g.cloud.Requests(); len(requests) != 0 {
		t.Fatalf("a range of an original asked Nextcloud for %v", requests)
	}
	for part, want := range map[string]source.Original{
		"":          {StatusCode: http.StatusOK, ContentLength: 9},
		"bytes=4-8": {StatusCode: http.StatusPartialContent, ContentLength: 5, ContentRange: "bytes 4-8/9"},
	} {
		content, original, err = g.open(t, g.session, g.nextcloud, photo, source.OriginalRequest{Method: http.MethodHead, Range: part})
		if err != nil || content != "" || original.StatusCode != want.StatusCode || original.ContentLength != want.ContentLength ||
			original.ContentRange != want.ContentRange || original.TotalLength != 9 {
			t.Errorf("only the headers of %q = %q, %+v, %v", part, content, original, err)
		}
	}

	g.later(t)
	g.fetch(t)
	g.read(t)
	if requests := g.cloud.Requests(); len(requests) != 0 {
		t.Fatalf("importing from the disk asked Nextcloud for %v", requests)
	}
	g.wantPhotos(t, map[string]string{"cloud:a.jpg": "disks"})
}

func TestDiskCopyInAFolderWithASpaceAtTheEnd(t *testing.T) {
	g := newGallery(t)
	readyForChangeOver(t, g)
	g.save(t, "cloud:a.jpg", "cloud", 0)
	putLocal(t, g, "Photos /a.jpg", "disks", 0, 0)
	g.scan(t)
	if _, _, err := setDiskCopy(t, g, g.session, "photos", "/Photos ", false); err != nil {
		t.Fatalf("set disk copy: %v", err)
	}
	if content, _, err := g.open(t, g.session, g.nextcloud, g.photoIn(t, g.nextcloud), source.OriginalRequest{}); err != nil || content != jpegHeader+"disks" {
		t.Fatalf("the original = %q, %v", content, err)
	}
	for _, half := range [][2]any{{nil, "/"}, {"photos", nil}} {
		_, err := g.pool.Exec(t.Context(), `
			UPDATE carlina.source_bindings SET disk_root_reference = $2, disk_path = $3
			WHERE source_binding_id = $1::uuid`, g.nextcloud, half[0], half[1])
		if refusal := (*pgconn.PgError)(nil); !errors.As(err, &refusal) || refusal.ConstraintName != "source_bindings_kind_shape" {
			t.Errorf("only half of a disk copy %v: %v", half, err)
		}
	}
}

func TestDiskCopyFallsBackToNextcloud(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, g *gallery){
		"other size": func(t *testing.T, g *gallery) {
			putLocal(t, g, "a.jpg", "disks and more", 0, 0)
		},
		"other second": func(t *testing.T, g *gallery) {
			putLocal(t, g, "a.jpg", "disks", 1, 0)
		},
		"symbolic link": func(t *testing.T, g *gallery) {
			putLocal(t, g, "target.jpg", "disks", 0, 0)
			if err := os.Remove(filepath.Join(g.folder, "a.jpg")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("target.jpg", filepath.Join(g.folder, "a.jpg")); err != nil {
				t.Fatal(err)
			}
		},
		"folder in its place": func(t *testing.T, g *gallery) {
			if err := os.Remove(filepath.Join(g.folder, "a.jpg")); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(g.folder, "a.jpg"), 0o700); err != nil {
				t.Fatal(err)
			}
		},
		"missing file": func(t *testing.T, g *gallery) {
			if err := os.Remove(filepath.Join(g.folder, "a.jpg")); err != nil {
				t.Fatal(err)
			}
		},
		"root not configured": func(t *testing.T, g *gallery) {
			g.exec(t, `UPDATE carlina.source_bindings SET disk_root_reference = 'withdrawn' WHERE source_binding_id = $1::uuid`, g.nextcloud)
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGallery(t)
			cloudFileWithDiskCopy(t, g)
			change(t, g)
			photo := g.photoIn(t, g.nextcloud)

			g.cloud.Requests()
			content, _, err := g.open(t, g.session, g.nextcloud, photo, source.OriginalRequest{})
			if err != nil || content != jpegHeader+"cloud" {
				t.Fatalf("the original = %q, %v, want Nextcloud", content, err)
			}
			if requests := g.cloud.Requests(); !slices.Contains(requests, "open "+cloudFolder+"/a.jpg") {
				t.Fatalf("opening the original did not ask Nextcloud for it: %v", requests)
			}

			g.cloud.Requests()
			g.later(t)
			g.fetch(t)
			g.read(t)
			if requests := g.cloud.Requests(); !slices.Contains(requests, "open "+cloudFolder+"/a.jpg") {
				t.Fatalf("importing did not ask Nextcloud for it: %v", requests)
			}
			g.wantPhotos(t, map[string]string{"cloud:a.jpg": "cloud"})
		})
	}
}

func TestDiskCopyFailsWhenTheFileChangesWhileItIsRead(t *testing.T) {
	t.Run("original", func(t *testing.T) {
		g := newGallery(t)
		readyForChangeOver(t, g)
		g.save(t, "cloud:a.jpg", "0123456789", 0)
		putLocal(t, g, "a.jpg", "abcdefghij", 0, 0)
		g.scan(t)
		if _, _, err := setDiskCopy(t, g, g.session, "photos", "/", false); err != nil {
			t.Fatal(err)
		}
		photo := g.photoIn(t, g.nextcloud)
		g.cloud.Requests()
		original, err := g.sources.OpenOriginal(t.Context(), g.session, g.nextcloud, photo,
			source.OriginalRequest{Method: http.MethodGet})
		if err != nil {
			t.Fatal(err)
		}
		defer original.Body.Close() //nolint:errcheck
		first := make([]byte, 4)
		if _, err := io.ReadFull(original.Body, first); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
		if err := os.WriteFile(filepath.Join(g.folder, "a.jpg"), []byte(jpegHeader+"ABCDEFGHIJ"), 0o600); err != nil {
			t.Fatal(err)
		}
		rest, err := io.ReadAll(original.Body)
		if !errors.Is(err, source.ErrChanged) || int64(len(first)+len(rest)) >= int64(len(jpegHeader+"abcdefghij")) {
			t.Fatalf("read %d bytes and %v, want a changed error", len(first)+len(rest), err)
		}
		if requests := g.cloud.Requests(); len(requests) != 0 {
			t.Fatalf("a changed file was fetched from Nextcloud instead: %v", requests)
		}
	})
	t.Run("import", func(t *testing.T) {
		g := newGallery(t)
		readyForChangeOver(t, g)
		g.save(t, "cloud:a.jpg", "0123456789", 0)
		putLocal(t, g, "a.jpg", "abcdefghij", 0, 0)
		g.scan(t)
		if _, _, err := setDiskCopy(t, g, g.session, "photos", "/", false); err != nil {
			t.Fatal(err)
		}
		g.cloud.Requests()
		if _, err := g.sources.TopUpImports(t.Context()); err != nil {
			t.Fatal(err)
		}
		job, found, err := g.queue.ClaimKind(t.Context(), "source", source.ImportJobKind, "disk-copy-test")
		if err != nil || !found {
			t.Fatalf("claim import = %+v, %t, %v", job, found, err)
		}
		var payload struct {
			MaterializationID string `json:"materialization_id"`
		}
		if err := json.Unmarshal(job.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		original, err := g.sources.OpenMaterialization(t.Context(), job.CurrentLease(), payload.MaterializationID)
		if err != nil {
			t.Fatal(err)
		}
		defer original.Body.Close() //nolint:errcheck
		time.Sleep(10 * time.Millisecond)
		if err := os.WriteFile(filepath.Join(g.folder, "a.jpg"), []byte(jpegHeader+"ABCDEFGHIJ"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err = io.ReadAll(original.Body)
		var fault *source.ImportFault
		if !errors.As(err, &fault) || fault.Code != source.FailedChanged || !errors.Is(err, source.ErrChanged) {
			t.Fatalf("import read error = %v, want changed", err)
		}
		if requests := g.cloud.Requests(); len(requests) != 0 {
			t.Fatalf("a changed file was fetched from Nextcloud instead: %v", requests)
		}
	})
}

func TestDiskCopyShowsNothingWithoutTheAccountOrServer(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, g *gallery){
		"no password": func(t *testing.T, g *gallery) {
			g.exec(t, `UPDATE carlina.connector_credentials
				SET state = 'superseded', revoked_at = clock_timestamp()
				WHERE connector_account_id = $1::uuid AND state = 'active'`, g.account)
		},
		"account needs another password": func(t *testing.T, g *gallery) {
			g.exec(t, `UPDATE carlina.connector_accounts
				SET state = 'reauthorization_required', updated_at = clock_timestamp()
				WHERE connector_account_id = $1::uuid`, g.account)
		},
		"account is switched off": func(t *testing.T, g *gallery) {
			g.exec(t, `UPDATE carlina.connector_accounts
				SET state = 'revoked', revoked_at = clock_timestamp(), updated_at = clock_timestamp()
				WHERE connector_account_id = $1::uuid`, g.account)
		},
		"server is switched off": func(t *testing.T, g *gallery) {
			g.exec(t, `UPDATE carlina.settings
				SET value = jsonb_build_object('url', '', 'own_network', false)
				WHERE topic = 'nextcloud'`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGallery(t)
			readyForChangeOver(t, g)
			g.save(t, "cloud:a.jpg", "cloud", 0)
			putLocal(t, g, "a.jpg", "disks", 0, 0)
			g.scan(t)
			if _, _, err := setDiskCopy(t, g, g.session, "photos", "/", false); err != nil {
				t.Fatal(err)
			}
			if _, err := g.sources.TopUpImports(t.Context()); err != nil {
				t.Fatal(err)
			}
			job, found, err := g.queue.ClaimKind(t.Context(), "source", source.ImportJobKind, "disk-copy-test")
			if err != nil || !found {
				t.Fatalf("claim import = %+v, %t, %v", job, found, err)
			}
			var payload struct {
				MaterializationID string `json:"materialization_id"`
			}
			if err := json.Unmarshal(job.Payload, &payload); err != nil {
				t.Fatal(err)
			}
			photo := g.photoIn(t, g.nextcloud)
			change(t, g)
			g.cloud.Requests()

			if content, _, err := g.open(t, g.session, g.nextcloud, photo, source.OriginalRequest{}); !errors.Is(err, source.ErrNotFound) || content != "" {
				t.Fatalf("the original = %q, %v, want not found", content, err)
			}
			original, err := g.sources.OpenMaterialization(t.Context(), job.CurrentLease(), payload.MaterializationID)
			if !errors.Is(err, source.ErrNotFound) || original.Body != nil {
				t.Fatalf("the import = %+v, %v, want not found", original, err)
			}
			if requests := g.cloud.Requests(); len(requests) != 0 {
				t.Fatalf("a source without permission asked Nextcloud for %v", requests)
			}
		})
	}
}

func TestDiskCopyNeedsAdministratorOwnerOrManager(t *testing.T) {
	g := newGallery(t)
	readyForChangeOver(t, g)
	g.save(t, "cloud:a.jpg", "cloud", 0)
	putLocal(t, g, "a.jpg", "disks", 0, 0)
	g.scan(t)
	auditBefore := number(t, g, `SELECT count(*) FROM carlina.audit_events WHERE event_type LIKE 'source.disk_copy_%'`)
	for name, session := range map[string]identity.Session{
		"a member who is no administrator":  g.person(t, "member", "user", "owner"),
		"an administrator without a role":   g.person(t, "stranger", "admin", ""),
		"an administrator as contributor":   g.person(t, "contributor", "admin", "contributor"),
		"a manager who is no administrator": g.person(t, "manager-user", "user", "manager"),
	} {
		look, binding, err := setDiskCopy(t, g, session, "photos", "/", false)
		if !errors.Is(err, source.ErrForbidden) || binding.ID != "" || look.LookedAt != 0 {
			t.Errorf("%s set a disk copy: %+v, %+v, %v", name, look, binding, err)
		}
		if root, path := diskCopyInDB(t, g, g.nextcloud); root != "" || path != "" {
			t.Errorf("%s changed the disk copy to %q %q", name, root, path)
		}
	}
	program := g.session
	program.Program = &identity.Program{ID: "disk-copy-test", Name: "Program"}
	if _, binding, err := setDiskCopy(t, g, program, "photos", "/", false); !errors.Is(err, source.ErrForbidden) || binding.ID != "" {
		t.Errorf("a program set a disk copy: %+v, %v", binding, err)
	}
	if _, err := g.sources.ClearDiskCopy(t.Context(), program, g.nextcloud, "test"); !errors.Is(err, source.ErrForbidden) {
		t.Errorf("a program cleared a disk copy: %v", err)
	}
	if root, path := diskCopyInDB(t, g, g.nextcloud); root != "" || path != "" {
		t.Fatalf("a refused disk copy changed the source to %q %q", root, path)
	}
	if auditAfter := number(t, g, `SELECT count(*) FROM carlina.audit_events WHERE event_type LIKE 'source.disk_copy_%'`); auditAfter != auditBefore {
		t.Fatal("a refused disk copy wrote to the audit log")
	}

	t.Run("the session ends during the comparison", func(t *testing.T) {
		changing := newChanging(t)
		readyForChangeOver(t, changing.gallery)
		changing.gallery.save(t, "cloud:a.jpg", "cloud", 0)
		putLocal(t, changing.gallery, "a.jpg", "disks", 0, 0)
		changing.scan(t)
		revoked := false
		changing.before("WITH files AS (", func() {
			changing.exec(t, `UPDATE carlina.sessions
				SET revoked_at = clock_timestamp(), revocation_reason = 'test'
				WHERE session_id = $1::uuid`, changing.session.ID)
			revoked = true
		})
		_, binding, err := changing.sources.SetDiskCopy(changing.Context(), changing.session, changing.nextcloud,
			source.DiskCopyInput{RootID: "photos", Path: "/"}, "disk-copy")
		changing.before("", nil)
		if !revoked {
			t.Fatal("the disk copy did not compare the folder")
		}
		if !errors.Is(err, source.ErrForbidden) || binding.ID != "" {
			t.Fatalf("a disk copy with a session that ended meanwhile = %+v, %v", binding, err)
		}
		if root, path := diskCopyInDB(t, changing.gallery, changing.nextcloud); root != "" || path != "" {
			t.Fatalf("a disk copy with a session that ended meanwhile changed the source to %q %q", root, path)
		}
		if count := number(t, changing.gallery, `SELECT count(*) FROM carlina.audit_events WHERE event_type LIKE 'source.disk_copy_%'`); count != 0 {
			t.Fatal("a disk copy with a session that ended meanwhile wrote to the audit log")
		}
	})

	// An administrator who manages the library may point somebody else's
	// Nextcloud source at the folder.
	manager := g.person(t, "manager", "admin", "manager")
	look, binding, err := setDiskCopy(t, g, manager, "photos", "/", false)
	if err != nil || look != (source.ChangeOverLook{LookedAt: 1, Same: 1}) {
		t.Fatalf("a manager set somebody else's disk copy = %+v, %+v, %v", look, binding, err)
	}
	if binding.ID != g.nextcloud || binding.DiskCopy == nil || binding.DiskCopy.RootLabel != "Photos" || binding.DiskCopy.Path != "/" {
		t.Fatalf("the source after setting a disk copy = %+v", binding)
	}
	if root, path := diskCopyInDB(t, g, g.nextcloud); root != "photos" || path != "/" {
		t.Fatalf("the saved disk copy = %q %q", root, path)
	}
	var details string
	if err := g.pool.QueryRow(t.Context(), `
		SELECT details::text FROM carlina.audit_events
		WHERE event_type = 'source.disk_copy_set' AND subject_id = $1`, g.nextcloud).Scan(&details); err != nil {
		t.Fatal(err)
	}
	if details != "{}" {
		t.Fatalf("the audit details contain a path: %s", details)
	}

	foundDiskCopy := func(session identity.Session) *source.DiskCopy {
		t.Helper()
		bindings, err := g.sources.ListBindings(t.Context(), session)
		if err != nil {
			t.Fatal(err)
		}
		for _, one := range bindings {
			if one.ID == g.nextcloud {
				return one.DiskCopy
			}
		}
		t.Fatal("the source is not in the list")
		return nil
	}
	if seen := foundDiskCopy(g.session); seen == nil || seen.RootLabel != "Photos" || seen.Path != "/" {
		t.Fatalf("an administrator who may change it sees disk_copy = %+v", seen)
	}
	if seen := foundDiskCopy(program); seen != nil {
		t.Fatalf("a program sees disk_copy = %+v", seen)
	}
	g.exec(t, `UPDATE carlina.library_memberships SET role = 'contributor'
		WHERE library_id = $1::uuid AND user_id = $2::uuid`, g.library, g.session.User.ID)
	if seen := foundDiskCopy(g.session); seen != nil {
		t.Fatalf("a contributor sees disk_copy = %+v", seen)
	}
	g.exec(t, `UPDATE carlina.library_memberships SET role = 'owner'
		WHERE library_id = $1::uuid AND user_id = $2::uuid`, g.library, g.session.User.ID)

	cleared, err := clearDiskCopy(t, g, manager)
	if err != nil || cleared.ID != g.nextcloud || cleared.DiskCopy != nil {
		t.Fatalf("clear somebody else's disk copy = %+v, %v", cleared, err)
	}
	if root, path := diskCopyInDB(t, g, g.nextcloud); root != "" || path != "" {
		t.Fatalf("after clearing, the disk copy = %q %q", root, path)
	}
}

func TestDiskCopyComparesLikeChangeOver(t *testing.T) {
	g := newGallery(t)
	readyForChangeOver(t, g)
	if _, _, err := setDiskCopy(t, g, g.session, "photos", "/", false); !errors.Is(err, source.ErrNothingToCompare) {
		t.Fatalf("a disk copy of an empty source = %v, want nothing to compare", err)
	}
	g.save(t, "cloud:a.jpg", "cloud", 0)
	putLocal(t, g, "other.jpg", "cloud", 0, 0)
	g.scan(t)
	look, binding, err := setDiskCopy(t, g, g.session, "photos", "/", false)
	if !errors.Is(err, source.ErrNotTheSame) || binding.ID != "" || look != (source.ChangeOverLook{LookedAt: 1, Missing: 1}) {
		t.Fatalf("a disk copy of another folder = %+v, %+v, %v", look, binding, err)
	}
	look, binding, err = setDiskCopy(t, g, g.session, "photos", "/", true)
	if err != nil || binding.ID != "" || look != (source.ChangeOverLook{LookedAt: 1, Missing: 1}) {
		t.Fatalf("only_look of another folder = %+v, %+v, %v", look, binding, err)
	}
	if root, path := diskCopyInDB(t, g, g.nextcloud); root != "" || path != "" {
		t.Fatalf("a refused disk copy changed the source to %q %q", root, path)
	}
}

func TestDiskCopyOnlyLookDeleteAndChangeOver(t *testing.T) {
	t.Run("only look changes nothing", func(t *testing.T) {
		g := newGallery(t)
		readyForChangeOver(t, g)
		g.save(t, "cloud:a.jpg", "cloud", 0)
		putLocal(t, g, "a.jpg", "disks", 0, 0)
		g.scan(t)
		before := sourceTables(t, g, g.nextcloud, true)
		auditBefore := number(t, g, `SELECT count(*) FROM carlina.audit_events`)
		look, binding, err := setDiskCopy(t, g, g.session, "photos", "/", true)
		if err != nil || binding.ID != "" || look != (source.ChangeOverLook{LookedAt: 1, Same: 1}) {
			t.Fatalf("only_look = %+v, %+v, %v", look, binding, err)
		}
		if after := sourceTables(t, g, g.nextcloud, true); after != before {
			t.Fatal("only_look changed the source or its files")
		}
		if auditAfter := number(t, g, `SELECT count(*) FROM carlina.audit_events`); auditAfter != auditBefore {
			t.Fatal("only_look wrote to the audit log")
		}
		if root, path := diskCopyInDB(t, g, g.nextcloud); root != "" || path != "" {
			t.Fatalf("only_look saved a disk copy %q %q", root, path)
		}
	})

	t.Run("delete goes back to Nextcloud", func(t *testing.T) {
		g := newGallery(t)
		cloudFileWithDiskCopy(t, g)
		photo := g.photoIn(t, g.nextcloud)
		cleared, err := clearDiskCopy(t, g, g.session)
		if err != nil || cleared.ID != g.nextcloud || cleared.DiskCopy != nil {
			t.Fatalf("clear disk copy = %+v, %v", cleared, err)
		}
		if root, path := diskCopyInDB(t, g, g.nextcloud); root != "" || path != "" {
			t.Fatalf("after clearing, the disk copy = %q %q", root, path)
		}
		second, err := clearDiskCopy(t, g, g.session)
		if err != nil || second.ID != g.nextcloud || second.DiskCopy != nil {
			t.Fatalf("clear disk copy again = %+v, %v", second, err)
		}
		if count := number(t, g, `SELECT count(*) FROM carlina.audit_events WHERE event_type = 'source.disk_copy_cleared'`); count != 1 {
			t.Fatalf("clearing twice wrote %d audit events", count)
		}
		g.cloud.Requests()
		content, _, err := g.open(t, g.session, g.nextcloud, photo, source.OriginalRequest{})
		if err != nil || content != jpegHeader+"cloud" {
			t.Fatalf("the original after clearing = %q, %v", content, err)
		}
		if requests := g.cloud.Requests(); !slices.Contains(requests, "open "+cloudFolder+"/a.jpg") {
			t.Fatalf("clearing did not go back to Nextcloud: %v", requests)
		}
	})

	t.Run("change over afterwards leaves no disk copy", func(t *testing.T) {
		g := newGallery(t)
		cloudFileWithDiskCopy(t, g)
		g.work(t)
		mustChangeOver(t, g)
		if root, path := diskCopyInDB(t, g, g.nextcloud); root != "" || path != "" {
			t.Fatalf("after change-over, the disk copy = %q %q", root, path)
		}
		g.work(t)
		g.wantPhotos(t, map[string]string{"a.jpg": "disks"})
	})
}
