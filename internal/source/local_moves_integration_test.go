//go:build integration && linux

package source_test

import (
	"context"
	"errors"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/managedpurge"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/workers"
)

// changing is a gallery that may change its folder on this server, and the one in
// Nextcloud.
type changing struct {
	*gallery
	*testing.T
	// source is the ID of the one that a test is about.
	source    string
	moves     *sourcemutation.Repository
	processor *sourcemutation.Processor
	purges    *managedpurge.Repository
	purger    *managedpurge.Processor
	worker    *workers.SourceWorker
	*moment
}

// moment lets something happen once, just before the gallery sends a certain statement
// to the database, or while a scan looks at the disk.
type moment struct {
	mutex     sync.Mutex
	statement string
	happens   func()

	// source is the one whose scan matters, scanner its connection, and pauses how often
	// it still lets go of the database before something happens.
	source  string
	scanner *pgx.Conn
	pauses  int
}

func (moment *moment) before(statement string, happens func()) {
	moment.mutex.Lock()
	defer moment.mutex.Unlock()
	moment.statement, moment.pauses, moment.happens = statement, 0, happens
}

// duringScan counts the moments from now on in which a scan of a source has no transaction
// open: after each statement, and before the next transaction, because in between it can
// have looked at the disk.
func (moment *moment) duringScan(source string, number int, happens func()) {
	moment.mutex.Lock()
	defer moment.mutex.Unlock()
	moment.source, moment.pauses, moment.happens = source, number, happens
}

func (moment *moment) TraceQueryStart(ctx context.Context, connection *pgx.Conn, query pgx.TraceQueryStartData) context.Context {
	if query.SQL == "begin" {
		moment.pause(connection)
	}
	moment.mutex.Lock()
	switch {
	case strings.Contains(query.SQL, "pg_try_advisory_lock") && query.Args[0] == moment.source:
		moment.scanner = connection
	case strings.Contains(query.SQL, "pg_advisory_unlock") && moment.scanner == connection:
		moment.scanner = nil
	}
	happens := moment.happens
	if happens == nil || moment.pauses > 0 || !strings.Contains(query.SQL, moment.statement) {
		moment.mutex.Unlock()
		return ctx
	}
	moment.happens = nil
	moment.mutex.Unlock()
	happens()
	return ctx
}

func (moment *moment) TraceQueryEnd(_ context.Context, connection *pgx.Conn, _ pgx.TraceQueryEndData) {
	moment.pause(connection)
}

func (moment *moment) pause(connection *pgx.Conn) {
	moment.mutex.Lock()
	happens := moment.happens
	if happens == nil || moment.pauses == 0 || connection != moment.scanner || connection.PgConn().TxStatus() != 'I' {
		moment.mutex.Unlock()
		return
	}
	if moment.pauses--; moment.pauses > 0 {
		moment.mutex.Unlock()
		return
	}
	moment.happens = nil
	moment.mutex.Unlock()
	happens()
}

func newChanging(t *testing.T) *changing {
	t.Helper()
	g := &changing{T: t, moment: &moment{}}
	config, err := pgxpool.ParseConfig(testdb.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.Tracer, config.MaxConns = g.moment, 16
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	g.gallery = newGalleryIn(t, pool)
	if g.moves, err = sourcemutation.NewRepository(g.pool, g.queue); err == nil {
		g.processor, err = sourcemutation.NewProcessor(g.moves, g.sources)
	}
	if err == nil {
		g.purges, err = managedpurge.New(g.pool, g.queue)
	}
	if err == nil {
		g.purger, err = managedpurge.NewProcessor(g.pool, g.queue, nil)
	}
	if err == nil {
		g.worker, err = workers.NewSource(g.queue, g.sources, workers.SourceOptions{WorkerID: "test"}, g.processor)
	}
	if err != nil {
		t.Fatal(err)
	}
	g.processor.Folders, g.purger.Folders = g.sources, g.sources
	g.worker.SetManagedPurgeProcessor(g.purger)
	g.allow()
	g.source = g.server
	return g
}

// path is where a file of the source is for the gallery.
func (g *changing) path(name string) string {
	if g.source == g.nextcloud {
		return path.Join(cloudFolder, name)
	}
	return path.Join("/", name)
}

// save is the same as in gallery, but for the source of the test.
func (g *changing) save(t *testing.T, name, content string, age int) {
	t.Helper()
	if g.source == g.nextcloud {
		name = "cloud:" + name
	}
	g.gallery.save(t, name, content, age)
}

// write saves a file that is no JPEG.
func (g *changing) write(name, content string) {
	g.Helper()
	if g.source == g.nextcloud {
		g.cloud.Put(g.path(name), []byte(content), photoTime)
		return
	}
	place := filepath.Join(g.folder, name)
	if err := errors.Join(os.MkdirAll(filepath.Dir(place), 0o700), os.WriteFile(place, []byte(content), 0o600)); err != nil {
		g.Fatal(err)
	}
}

func (g *changing) remove(name string) {
	g.Helper()
	if g.source == g.nextcloud {
		g.cloud.Remove(g.path(name))
		g.cloud.EmptyTrash()
	} else if err := os.Remove(filepath.Join(g.folder, name)); err != nil {
		g.Fatal(err)
	}
}

// content gives the files of the source by their paths. Those that are in the trash are
// below it, also in Nextcloud.
func (g *changing) content() map[string]string {
	g.Helper()
	if g.source == g.nextcloud {
		return g.cloud.ContentOf(cloudFolder, trash)
	}
	return source.ContentOf(g.T, g.folder)
}

func (g *changing) allow() {
	g.Helper()
	if binding, err := g.sources.SetMayChange(g.Context(), g.session, g.server, true, "test"); err != nil || !binding.MayChange {
		g.Fatalf("let the gallery change the folder: %+v, %v", binding, err)
	}
}

// photo gives the ID of the photo whose file is at this place, for people.
func (g *changing) photo(name string) string {
	g.Helper()
	return g.text(`
		SELECT source_asset.asset_id::text FROM carlina.source_assets AS source_asset JOIN carlina.source_objects AS file USING (source_object_id)
		WHERE file.source_binding_id = $1::uuid AND file.path = $2`, g.source, g.path(name))
}

func (g *changing) text(query string, arguments ...any) (text string) {
	g.Helper()
	if err := g.pool.QueryRow(g.Context(), query, arguments...).Scan(&text); err != nil {
		g.Fatalf("%s: %v", query, err)
	}
	return text
}

func (g *changing) tryToBegin(photo string, operation sourcemutation.Operation) error {
	actor := sourcemutation.Actor{UserID: g.session.User.ID, SessionID: g.session.ID, RequestID: "test"}
	return pgx.BeginTxFunc(g.Context(), g.pool, pgx.TxOptions{IsoLevel: pgx.Serializable}, func(tx pgx.Tx) error {
		return g.moves.Begin(g.Context(), tx, actor, photo, operation)
	})
}

func (g *changing) begin(photo string, operation sourcemutation.Operation) {
	g.Helper()
	if err := g.tryToBegin(photo, operation); err != nil {
		g.Fatalf("begin to %s a photo: %v", operation, err)
	}
}

// moveAll does what waits for the worker of the sources until nothing is left.
func (g *changing) moveAll() {
	g.Helper()
	for range 100 {
		g.later(g.T)
		summary, err := g.worker.RunOnce(g.Context(), 10)
		if err != nil {
			g.Fatal(err)
		}
		if summary == (workers.SourceSummary{}) {
			return
		}
	}
	g.Fatal("there is no end to the work")
}

func (g *changing) move(photo string, operation sourcemutation.Operation) {
	g.Helper()
	g.begin(photo, operation)
	g.moveAll()
}

func (g *changing) wantState(photo, want string) {
	g.Helper()
	state := g.text(`
		SELECT photo.state || ' ' || COALESCE((SELECT event.transition || COALESCE(' ' || event.failure_code, '') FROM carlina.asset_lifecycle_events AS event
			WHERE event.asset_id = photo.asset_id ORDER BY event.generation DESC LIMIT 1), '')
		FROM carlina.assets AS photo WHERE photo.asset_id = $1::uuid`, photo)
	if state != want {
		g.Fatalf("the photo is %s, want %s", state, want)
	}
}

// wantFiles compares the folder with names and what is in the files.
func (g *changing) wantFiles(want map[string]string) {
	g.Helper()
	got := g.content()
	for name, content := range got {
		got[name] = strings.TrimPrefix(content, jpegHeader)
	}
	if !maps.Equal(got, want) {
		g.Fatalf("the folder has %v, want %v", got, want)
	}
}

// rename also takes paths of the gallery.
func (g *changing) rename(from, to string) {
	g.Helper()
	if g.source == g.nextcloud {
		if !strings.HasPrefix(from, "/") {
			from, to = g.path(from), g.path(to)
		}
		g.cloud.Rename(from, to)
		return
	}
	if err := errors.Join(os.MkdirAll(filepath.Dir(filepath.Join(g.folder, to)), 0o700),
		os.Rename(filepath.Join(g.folder, from), filepath.Join(g.folder, to))); err != nil {
		g.Fatal(err)
	}
}

// takeAway disconnects the drive. What is left is the empty folder in which it appears,
// or nothing.
func (g *changing) takeAway(place bool) {
	g.Helper()
	err := os.Rename(g.folder, g.folder+"-elsewhere")
	if err == nil && place {
		err = os.Mkdir(g.folder, 0o700)
	}
	if err != nil {
		g.Fatal(err)
	}
}

func (g *changing) bringBack() {
	g.Helper()
	// Remove fails if the gallery has put something there.
	if err := os.Remove(g.folder); err != nil && !errors.Is(err, os.ErrNotExist) {
		g.Fatal(err)
	}
	if err := os.Rename(g.folder+"-elsewhere", g.folder); err != nil {
		g.Fatal(err)
	}
}

// onlyNames makes files like those on a drive that cannot tell them apart. A file with
// several names is known only by its path too.
func (g *changing) onlyNames(names ...string) {
	g.Helper()
	for _, name := range names {
		if err := os.Link(filepath.Join(g.folder, name), filepath.Join(g.T.TempDir(), "another-name")); err != nil {
			g.Fatal(err)
		}
	}
}

// checkTrash is a scan that also looks into the trash, as one does every day.
func (g *changing) checkTrash() {
	g.Helper()
	g.exec(g.T, `UPDATE carlina.source_bindings SET trash_checked_at = NULL`)
	g.work(g.T)
}

func (g *changing) wantEmptied(photo string, want bool) {
	g.Helper()
	if emptied := g.text(`
		SELECT (file.trash_emptied_at IS NOT NULL)::text FROM carlina.source_objects AS file JOIN carlina.source_assets USING (source_object_id)
		WHERE asset_id = $1::uuid`, photo); emptied != strconv.FormatBool(want) {
		g.Fatalf("the file is gone from the trash: %s, want %t", emptied, want)
	}
}

// inAnotherLibrary adds a folder of the source to another library of the same person.
func (g *changing) inAnotherLibrary(t *testing.T, name, folder string) (sourceID string) {
	t.Helper()
	if g.source == g.server {
		return g.gallery.inAnotherLibrary(t, name, folder)
	}
	added, err := g.sources.CreateGrant(t.Context(), g.session, source.CreateGrantInput{
		ConnectorAccountID: g.account, LibraryID: g.anotherLibrary(t, name), RootPath: g.path(folder)}, "test")
	if err != nil {
		t.Fatal(err)
	}
	return added.Grant.ID
}

// inAnotherLibrary adds a folder on this server to another library of the same person.
func (g *gallery) inAnotherLibrary(t *testing.T, name, folder string) (sourceID string) {
	t.Helper()
	added, err := g.sources.CreateLocalBinding(t.Context(), g.session,
		source.CreateLocalBindingInput{LibraryID: g.anotherLibrary(t, name), RootID: "photos", RootPath: folder}, "test")
	if err != nil {
		t.Fatal(err)
	}
	return added.Binding.ID
}

func (g *gallery) anotherLibrary(t *testing.T, name string) (library string) {
	t.Helper()
	if err := g.pool.QueryRow(t.Context(), `
		WITH library AS (
			INSERT INTO carlina.libraries (library_key, name, original_store_id, preview_store_id)
			SELECT lower($2), $2, original_store_id, preview_store_id FROM carlina.libraries WHERE library_id = $1::uuid RETURNING library_id)
		INSERT INTO carlina.library_memberships (library_id, user_id, role) SELECT library_id, $3::uuid, 'owner' FROM library
		RETURNING library_id::text`, g.library, name, g.session.User.ID).Scan(&library); err != nil {
		t.Fatal(err)
	}
	return library
}

const trash = ".carlina-trash/"

func TestWhoMayLetTheGalleryChangeAFolder(t *testing.T) {
	g := newGallery(t)
	allow := func(session identity.Session, sourceID string) error {
		_, err := g.sources.SetMayChange(t.Context(), session, sourceID, true, "test")
		return err
	}
	for name, test := range map[string]struct {
		session identity.Session
		source  string
		want    error
	}{
		"an administrator without a role in the library": {g.person(t, "admin", "admin", ""), g.server, source.ErrNotFound},
		"an administrator who only adds photos":          {g.person(t, "helper", "admin", "contributor"), g.server, source.ErrForbidden},
		"the owner of the library":                       {g.person(t, "owner", "user", "owner"), g.server, source.ErrForbidden},
		"a folder in Nextcloud":                          {g.session, g.nextcloud, source.ErrInvalidInput},
		"no source":                                      {g.session, g.library, source.ErrNotFound},
	} {
		if err := allow(test.session, test.source); !errors.Is(err, test.want) {
			t.Errorf("%s: %v, want %v", name, err, test.want)
		}
	}

	g.save(t, "a.jpg", "a", 0)
	if err := os.Chmod(g.folder, 0o500); err != nil {
		t.Fatal(err)
	}
	var problem *source.CannotChange
	if err := allow(g.session, g.server); !errors.As(err, &problem) || problem.Reason != sourcemutation.FolderNotPermitted {
		t.Errorf("a folder of somebody else: %v", err)
	}
	if err := os.Chmod(g.folder, 0o700); err != nil {
		t.Fatal(err)
	}
	if count := number(t, g, `SELECT count(*) FROM carlina.source_bindings WHERE may_change AND kind = 'local_readonly'`); count != 0 {
		t.Fatal("the folder may change although nobody could decide that")
	}
	for range 2 {
		if err := allow(g.session, g.server); err != nil {
			t.Fatal(err)
		}
	}
	if count := number(t, g, `SELECT count(*) FROM carlina.audit_events WHERE event_type = 'source.may_change'`); count != 1 {
		t.Errorf("the audit log has %d entries, want one", count)
	}
	if got := source.ContentOf(t, g.folder); len(got) != 1 {
		t.Errorf("an attempt left something behind: %v", got)
	}
	binding, err := g.sources.SetMayChange(t.Context(), g.session, g.server, false, "test")
	if err != nil || binding.MayChange {
		t.Errorf("end it: %+v, %v", binding, err)
	}
}

func TestPhotosOfAFolderGoToTheTrashAndBack(t *testing.T) {
	g := newChanging(t)
	g.save(t, "2024/Italy/a.jpg", "first", 0)
	g.save(t, "2024/b.jpg", "b", 1)
	g.work(t)
	first := g.photo("2024/Italy/a.jpg")
	g.move(first, sourcemutation.Trash)
	g.wantState(first, "trashed completed")
	g.wantFiles(map[string]string{trash + "2024/Italy/a.jpg": "first", "2024/b.jpg": "b"})

	// Another photo gets the same name, and goes the same way.
	g.save(t, "2024/Italy/a.jpg", "second", 2)
	g.work(t)
	g.wantPhotos(t, map[string]string{"2024/Italy/a.jpg": "second", "2024/b.jpg": "b"})
	second := g.text(`
		SELECT asset_id::text FROM carlina.source_assets JOIN carlina.source_objects AS file USING (source_object_id)
		WHERE file.path = '/2024/Italy/a.jpg' AND file.mutation_state = 'active'`)
	g.move(second, sourcemutation.Trash)
	g.wantFiles(map[string]string{trash + "2024/Italy/a.jpg": "first", trash + "2024/Italy/a (2).jpg": "second", "2024/b.jpg": "b"})
	g.work(t)
	g.wantPhotos(t, map[string]string{"2024/b.jpg": "b"})

	// Both come back. Nothing is imported again.
	imports := number(t, g.gallery, `SELECT count(*) FROM carlina.jobs WHERE kind = 'source.materialize'`)
	if err := os.RemoveAll(filepath.Join(g.folder, "2024/Italy")); err != nil {
		t.Fatal(err)
	}
	g.move(second, sourcemutation.Restore)
	g.move(first, sourcemutation.Restore)
	want := map[string]string{"2024/Italy/a.jpg": "second", "2024/Italy/a (2).jpg": "first", "2024/b.jpg": "b"}
	g.wantFiles(want)
	g.wantState(first, "active completed")
	g.work(t)
	if got := g.photo("2024/Italy/a.jpg"); got != second {
		t.Error("the photo that came back is another one")
	}
	if now := number(t, g.gallery, `SELECT count(*) FROM carlina.jobs WHERE kind = 'source.materialize'`); now != imports {
		t.Errorf("%d photos were imported again", now-imports)
	}
	if count := number(t, g.gallery, `SELECT count(*) FROM carlina.source_objects WHERE source_binding_id = $1::uuid AND state = 'active'`, g.server); count != 3 {
		t.Errorf("the gallery knows %d files, want 3", count)
	}
	if _, err := os.Lstat(filepath.Join(g.folder, trash)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the empty trash is still there: %v", err)
	}
}

// interrupted lets something happen in the middle of a move: before the worker chooses a
// place, or instead of the move itself.
type interrupted struct {
	sourcemutation.Folders
	free func()
	move func(ctx context.Context, move func() error) error
}

type interruptedFolder struct {
	sourcemutation.Folder
	interrupted
}

func (folders interrupted) OpenFolder(ctx context.Context, sourceID, identity string) (sourcemutation.Folder, error) {
	folder, err := folders.Folders.OpenFolder(ctx, sourceID, identity)
	return interruptedFolder{folder, folders}, err
}

func (folder interruptedFolder) FreeInTrash(path string, taken []string) (string, error) {
	if folder.free != nil {
		folder.free()
	}
	return folder.Folder.FreeInTrash(path, taken)
}

func (folder interruptedFolder) Move(ctx context.Context, from, to, etag string) error {
	return folder.move(ctx, func() error { return folder.Folder.Move(ctx, from, to, etag) })
}

// Whatever moment a worker dies at and a scan comes by, there is one photo and one
// file, and the next worker finishes the move.
func TestAMoveThatStopsInTheMiddle(t *testing.T) {
	for _, disk := range []string{"a disk that knows its files", "a disk that only knows names"} {
		t.Run(disk, func(t *testing.T) {
			g := newChanging(t)
			g.save(t, "in/a.jpg", "a", 0)
			g.save(t, "in/b.jpg", "b", 1)
			if disk == "a disk that only knows names" {
				g.onlyNames("in/a.jpg", "in/b.jpg")
			}
			g.work(t)
			photo := g.photo("in/a.jpg")
			here := map[string]string{"in/a.jpg": "a", "in/b.jpg": "b"}
			inTrash := map[string]string{trash + "in/a.jpg": "a", "in/b.jpg": "b"}
			for _, moved := range []bool{false, true} {
				for _, operation := range []sourcemutation.Operation{sourcemutation.Trash, sourcemutation.Restore} {
					before, after := here, inTrash
					if operation == sourcemutation.Restore {
						before, after = inTrash, here
					}
					g.begin(photo, operation)
					g.scan(t)
					g.later(t)
					job, found, err := g.queue.ClaimKind(t.Context(), "source", "source.mutation", "dying")
					if err != nil || !found {
						t.Fatal(found, err)
					}
					ctx, stop := context.WithCancel(t.Context())
					g.processor.Folders = interrupted{Folders: g.sources, move: func(_ context.Context, move func() error) error {
						defer stop()
						if !moved {
							return errors.New("the worker dies")
						}
						return move()
					}}
					if err := g.processor.ProcessSourceMutation(ctx, job); err == nil {
						t.Fatal("the worker did not die")
					}
					g.processor.Folders = g.sources
					g.wantState(photo, string(operation)+"_pending requested")
					if moved {
						g.wantFiles(after)
					} else {
						g.wantFiles(before)
					}
					g.work(t)
					g.exec(t, `UPDATE carlina.jobs SET lease_expires_at = clock_timestamp() - interval '1 second' WHERE state = 'running'`)
					g.moveAll()
					g.wantFiles(after)
					g.wantState(photo, map[sourcemutation.Operation]string{sourcemutation.Trash: "trashed", sourcemutation.Restore: "active"}[operation]+" completed")
					g.work(t)
					shown := map[string]string{"in/b.jpg": "b"}
					if operation == sourcemutation.Restore {
						shown["in/a.jpg"] = "a"
					}
					g.wantPhotos(t, shown)
				}
			}
			if count := number(t, g.gallery, `SELECT count(*) FROM carlina.assets`); count != 2 {
				t.Errorf("there are %d photos, want 2", count)
			}
		})
	}
}

func TestAFileThatHasChangedStays(t *testing.T) {
	g := newChanging(t)
	g.save(t, "a.jpg", "old", 0)
	g.save(t, "b.jpg", "b", 0)
	g.work(t)
	edited, taken := g.photo("a.jpg"), g.photo("b.jpg")

	g.save(t, "a.jpg", "edited", 1)
	g.move(edited, sourcemutation.Trash)
	g.wantState(edited, "active rolled_back source.changed")
	g.wantFiles(map[string]string{"a.jpg": "edited", "b.jpg": "b"})
	if count := number(t, g.gallery, `SELECT count(*) FROM carlina.source_bindings WHERE next_scan_at <= clock_timestamp()`); count != 1 {
		t.Error("nobody looks at the changed file")
	}
	g.work(t)
	g.wantPhotos(t, map[string]string{"a.jpg": "edited", "b.jpg": "b"})

	// Somebody edits a photo that is in the trash, and somebody else restores it.
	g.move(taken, sourcemutation.Trash)
	g.save(t, trash+"b.jpg", "edited too", 1)
	g.move(taken, sourcemutation.Restore)
	g.wantState(taken, "trashed rolled_back source.changed")
	g.wantFiles(map[string]string{"a.jpg": "edited", trash + "b.jpg": "edited too"})
	if count := number(t, g.gallery, `SELECT count(*) FROM carlina.source_objects WHERE trash_emptied_at IS NOT NULL`); count != 1 {
		t.Error("the gallery still offers to restore the photo")
	}
}

func TestAFolderThatIsAway(t *testing.T) {
	g := newChanging(t)
	g.save(t, "a.jpg", "a", 0)
	g.work(t)
	photo := g.photo("a.jpg")
	for _, place := range []bool{false, true} {
		g.takeAway(place)
		g.move(photo, sourcemutation.Trash)
		g.bringBack()
		g.wantState(photo, "active rolled_back source.away")
	}

	// A worker has begun, and then the drive is gone. Nobody knows where the file is
	// until it comes back, however long that takes.
	g.begin(photo, sourcemutation.Trash)
	g.exec(t, `UPDATE carlina.source_objects SET moving_to = '/`+trash+`a.jpg'`)
	g.takeAway(true)
	for range 10 {
		g.later(t)
		if _, err := g.worker.RunOnce(t.Context(), 1); err != nil {
			t.Fatal(err)
		}
	}
	g.wantState(photo, "trash_pending requested")
	g.bringBack()
	g.moveAll()
	g.wantState(photo, "trashed completed")
	g.wantFiles(map[string]string{trash + "a.jpg": "a"})
}

func TestSomebodyLosesTheRightWhileAPhotoWaits(t *testing.T) {
	g := newChanging(t)
	g.save(t, "a.jpg", "a", 0)
	g.work(t)
	photo := g.photo("a.jpg")
	g.begin(photo, sourcemutation.Trash)
	if _, err := g.sources.SetMayChange(t.Context(), g.session, g.server, false, "test"); err != nil {
		t.Fatal(err)
	}
	g.moveAll()
	g.wantState(photo, "active rolled_back source.authority_lost")
	g.wantFiles(map[string]string{"a.jpg": "a"})
}

func TestSomebodyTakesAPhotoOutOfTheTrashByHand(t *testing.T) {
	g := newChanging(t)
	g.save(t, "a.jpg", "a", 0)
	g.save(t, "b.jpg", "b", 0)
	g.work(t)
	back, deleted := g.photo("a.jpg"), g.photo("b.jpg")
	g.move(back, sourcemutation.Trash)
	g.move(deleted, sourcemutation.Trash)
	g.rename(trash+"a.jpg", "found/again.jpg")
	if err := os.Remove(filepath.Join(g.folder, trash, "b.jpg")); err != nil {
		t.Fatal(err)
	}
	g.checkTrash()
	g.wantState(back, "active found")
	g.wantPhotos(t, map[string]string{"found/again.jpg": "a"})
	g.wantEmptied(deleted, true)
}

// After the last photo of a folder went to the trash, it is empty for people. It is
// not the empty place of a drive that is away.
func TestAFolderWhosePhotosAreAllInTheTrash(t *testing.T) {
	g := newChanging(t)
	g.save(t, "a.jpg", "a", 0)
	g.work(t)
	photo := g.photo("a.jpg")
	g.move(photo, sourcemutation.Trash)
	g.exec(t, `UPDATE carlina.source_folders SET external_id = 'local-v2-of-a-disk-that-cannot-tell'
		WHERE source_binding_id = $1::uuid AND parent_id IS NULL`, g.server)
	g.scan(t)
	g.wantAvailable(t, g.server)
	g.move(photo, sourcemutation.Restore)
	g.wantFiles(map[string]string{"a.jpg": "a"})
}

// While the account of its owner is switched off, a source is left alone, also if a scan had
// begun before. The look into the trash comes when the account is on again.
func TestTheTrashOfASwitchedOffAccount(t *testing.T) {
	g := newChanging(t)
	g.save(t, "a.jpg", "a", 0)
	g.work(t)
	g.trashed(g.photo("a.jpg"))
	for moment, reached := 1, true; reached; moment++ {
		g.exec(t, `UPDATE carlina.source_bindings SET trash_checked_at = NULL`)
		reached = false
		g.duringScan(g.source, moment, func() {
			reached = true
			g.exec(t, `UPDATE carlina.users SET state = 'disabled', disabled_at = clock_timestamp() WHERE user_id = $1::uuid`, g.session.User.ID)
		})
		g.scan(t)
		g.before("", nil)
		if late := g.text(`
			SELECT (count(*) FILTER (WHERE source.trash_checked_at > owner.disabled_at))::text
			FROM carlina.source_bindings AS source JOIN carlina.users AS owner ON owner.user_id = source.created_by
			WHERE source.source_binding_id = $1::uuid`, g.source); late != "0" {
			t.Errorf("at moment %d, the gallery looked into the trash of an account that is off", moment)
		}
		g.exec(t, `UPDATE carlina.users SET state = 'active', disabled_at = NULL WHERE user_id = $1::uuid`, g.session.User.ID)
		if moment == 1 && !reached {
			t.Fatal("the scan has done nothing")
		}
	}
}

// On a drive that cannot tell its files apart, a photo that somebody takes out of the
// trash by hand is a new one. If that goes to the trash too, the record of the old one
// must not stand for its file. Such drives often take a and A for the same name.
func TestAPlaceInTheTrashIsForOnePhoto(t *testing.T) {
	for name, place := range map[string]string{"a.jpg": "a (2).jpg", "A.jpg": "A (2).jpg"} {
		t.Run(name, func(t *testing.T) {
			g := newChanging(t)
			g.save(t, "a.jpg", "a", 0)
			g.save(t, "b.jpg", "b", 0)
			g.onlyNames("a.jpg")
			g.work(t)
			first := g.photo("a.jpg")
			g.trashed(first)
			g.rename(trash+"a.jpg", name)
			g.checkTrash()
			second := g.text(`
				SELECT asset_id::text FROM carlina.source_assets JOIN carlina.source_objects AS file USING (source_object_id)
				WHERE file.path = '/' || $1::text AND file.mutation_state = 'active' AND file.state = 'active'`, name)
			if second == first {
				t.Fatal("the drive can tell its files apart")
			}
			g.move(second, sourcemutation.Trash)
			g.wantFiles(map[string]string{trash + place: "a", "b.jpg": "b"})
			g.checkTrash()
			g.wantEmptied(first, true)
			g.wantEmptied(second, false)

			if err := g.purge(first); err != nil {
				t.Fatal(err)
			}
			g.moveAll()
			g.wantState(first, "purged completed")
			g.move(second, sourcemutation.Restore)
			g.wantState(second, "active completed")
			g.wantFiles(map[string]string{name: "a", "b.jpg": "b"})
		})
	}
}

// Two libraries can have the same folder. If both move the same file to the trash at
// once, only one of them has it there.
func TestTwoWorkersChooseAPlaceAtOnce(t *testing.T) {
	g := newChanging(t)
	g.save(t, "a.jpg", "a", 0)
	other := g.inAnotherLibrary(t, "Other", "/")
	if _, err := g.sources.SetMayChange(t.Context(), g.session, other, true, "test"); err != nil {
		t.Fatal(err)
	}
	g.work(t)
	rows, _ := g.pool.Query(t.Context(), `SELECT asset_id::text FROM carlina.source_assets ORDER BY source_binding_id = $1::uuid`, other)
	photos, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(photos) != 2 {
		t.Fatal(photos, err)
	}
	var claimed []jobs.Job
	for _, photo := range photos {
		g.begin(photo, sourcemutation.Trash)
		g.later(t)
		job, found, err := g.queue.ClaimKind(t.Context(), "source", "source.mutation", "worker")
		if err != nil || !found {
			t.Fatal(found, err)
		}
		claimed = append(claimed, job)
	}

	// Both workers come as far as they can without their jobs, and so neither can see
	// what the other one writes down.
	held, err := g.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer held.Rollback(t.Context()) //nolint:errcheck
	if _, err := held.Exec(t.Context(), `SELECT FROM carlina.jobs WHERE kind = 'source.mutation' FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	var both sync.WaitGroup
	for _, job := range claimed {
		both.Go(func() {
			if err := g.processor.ProcessSourceMutation(t.Context(), job); err != nil {
				t.Error(err)
			}
		})
	}
	for start := time.Now(); number(t, g.gallery, `
		SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) < 2; {
		if time.Since(start) > 20*time.Second {
			t.Fatal("the workers do not wait for each other")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := held.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	both.Wait()
	// Each of them has a place of its own, and whoever is faster takes the file there.
	files, place := source.ContentOf(t, g.folder), g.text(`
		SELECT COALESCE(string_agg(ltrim(file.trash_path, '/'), ' and '), '') FROM carlina.source_objects AS file
		JOIN carlina.source_assets USING (source_object_id) JOIN carlina.assets AS photo USING (asset_id) WHERE photo.state = 'trashed'`)
	if len(files) != 1 || files[place] != jpegHeader+"a" {
		t.Errorf("the folder has %v, and the photo in the trash is at %q", files, place)
	}
	if count := number(t, g.gallery, `SELECT count(*) FROM carlina.assets WHERE state = 'trashed'`); count != 1 {
		t.Errorf("%d photos are in the trash with one file", count)
	}
}

// The folder with its trash was copied to a new disk.
func TestTheTrashOnANewDisk(t *testing.T) {
	g := newChanging(t)
	g.save(t, "a.jpg", "a", 0)
	g.save(t, "b.jpg", "b", 1)
	g.work(t)
	photo := g.photo("a.jpg")
	g.move(photo, sourcemutation.Trash)
	for age, name := range []string{trash + "a.jpg", "b.jpg"} {
		g.save(t, "copy", strings.TrimSuffix(filepath.Base(name), ".jpg"), age)
		g.rename("copy", name)
	}
	g.checkTrash()
	g.wantEmptied(photo, false)
	g.move(photo, sourcemutation.Restore)
	g.wantState(photo, "active completed")
	g.work(t)
	g.wantPhotos(t, map[string]string{"a.jpg": "a", "b.jpg": "b"})
	if count := number(t, g.gallery, `SELECT count(*) FROM carlina.assets`); count != 2 {
		t.Errorf("there are %d photos, want 2", count)
	}
}

// A program can remove folders and add them. That is no way to the permission, which
// only a person gives.
func TestAFolderThatIsAddedAgain(t *testing.T) {
	g := newChanging(t)
	g.save(t, "a.jpg", "a", 0)
	g.save(t, "b.jpg", "b", 0)
	g.work(t)
	photo := g.photo("a.jpg")
	g.move(photo, sourcemutation.Trash)
	if err := g.sources.RevokeBinding(t.Context(), g.session, g.server, "test"); err != nil {
		t.Fatal(err)
	}
	again, err := g.sources.CreateLocalBinding(t.Context(), g.session,
		source.CreateLocalBindingInput{LibraryID: g.library, RootID: "photos", RootPath: "/"}, "test")
	if err != nil || again.Binding.ID != g.server || again.Binding.MayChange {
		t.Fatalf("add it again: %+v, %v", again.Binding, err)
	}
	g.work(t)
	if err := g.tryToBegin(g.photo("b.jpg"), sourcemutation.Trash); !errors.Is(err, sourcemutation.ErrUnsupported) {
		t.Errorf("move a photo to the trash: %v", err)
	}
	g.allow()
	g.checkTrash()
	g.move(photo, sourcemutation.Restore)
	g.wantFiles(map[string]string{"a.jpg": "a", "b.jpg": "b"})
}

// Somebody saves a new version between the look and the rename, and the worker dies
// before it has put that back.
func TestAnotherFileThatHasMovedGoesBack(t *testing.T) {
	for name, want := range map[string]map[string]string{
		"nothing is in its place":   {"in/a.jpg": "edited", "b.jpg": "b"},
		"something else took it":    {"in/a.jpg": "edited again", "in/a (2).jpg": "edited", "b.jpg": "b"},
		"its folder is not there":   {"in/a.jpg": "edited", "b.jpg": "b"},
		"somebody has taken it out": {"in/a.jpg": "edited", "b.jpg": "b"},
	} {
		t.Run(name, func(t *testing.T) {
			g := newChanging(t)
			g.save(t, "in/a.jpg", "a", 0)
			g.save(t, "b.jpg", "b", 0)
			g.work(t)
			photo := g.photo("in/a.jpg")
			g.begin(photo, sourcemutation.Trash)
			g.exec(t, `UPDATE carlina.source_objects SET moving_to = '/`+trash+`in/a.jpg' WHERE mutation_state = 'trash_pending'`)
			g.save(t, "in/a.jpg", "edited", 5)
			g.rename("in/a.jpg", trash+"in/a.jpg")
			switch name {
			case "something else took it":
				g.save(t, "in/a.jpg", "edited again", 6)
			case "its folder is not there":
				if err := os.Remove(filepath.Join(g.folder, "in")); err != nil {
					t.Fatal(err)
				}
			case "somebody has taken it out":
				g.rename(trash+"in/a.jpg", "in/a.jpg")
			}
			g.moveAll()
			g.wantState(photo, "active rolled_back source.changed")
			g.wantFiles(want)
			g.work(t)
			g.wantPhotos(t, want)
		})
	}
}

// The rename of a worker that hangs takes effect while the next one is at work.
func TestAMoveThatTakesEffectLate(t *testing.T) {
	g := newChanging(t)
	g.save(t, "a.jpg", "a", 0)
	g.save(t, "b.jpg", "b", 0)
	g.work(t)
	photo := g.photo("a.jpg")
	g.begin(photo, sourcemutation.Trash)
	g.exec(t, `UPDATE carlina.source_objects SET moving_to = '/`+trash+`a.jpg' WHERE mutation_state = 'trash_pending'`)
	late := sync.OnceFunc(func() { g.rename("a.jpg", trash+"a.jpg") })
	g.processor.Folders = interrupted{Folders: g.sources, free: late, move: func(_ context.Context, move func() error) error {
		late()
		return move()
	}}
	g.moveAll()
	g.wantState(photo, "trashed completed")
	g.wantFiles(map[string]string{trash + "a.jpg": "a", "b.jpg": "b"})
}

// A worker that hangs until its time is over leaves the file alone: by then, somebody
// can have it back.
func TestAWorkerThatComesBackLate(t *testing.T) {
	g := newChanging(t)
	g.save(t, "a.jpg", "a", 0)
	g.work(t)
	photo := g.photo("a.jpg")
	g.begin(photo, sourcemutation.Trash)
	g.later(t)
	queue, err := jobs.New(g.pool, jobs.Options{LeaseDuration: 3 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	moves, err := sourcemutation.NewRepository(g.pool, queue)
	if err != nil {
		t.Fatal(err)
	}
	slow, err := sourcemutation.NewProcessor(moves, g.sources)
	if err != nil {
		t.Fatal(err)
	}
	slow.Folders = interrupted{Folders: g.sources, move: func(ctx context.Context, move func() error) error {
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Second):
		}
		g.moveAll()
		g.wantState(photo, "trashed completed")
		g.move(photo, sourcemutation.Restore)
		return move()
	}}
	job, found, err := queue.ClaimKind(t.Context(), "source", "source.mutation", "slow")
	if err != nil || !found {
		t.Fatal(found, err)
	}
	if err := slow.ProcessSourceMutation(t.Context(), job); err == nil {
		t.Error("the worker did not notice that it is late")
	}
	g.wantState(photo, "active completed")
	g.wantFiles(map[string]string{"a.jpg": "a"})
}

// In a snapshot of a Btrfs disk, the same files are there again, with the same
// identity. One of them is no sign that somebody has taken a photo out of the trash.
func TestASnapshotOfAPhotoInTheTrash(t *testing.T) {
	g := newChanging(t)
	g.save(t, "a.jpg", "a", 0)
	g.save(t, "b.jpg", "b", 0)
	g.work(t)
	photo := g.photo("a.jpg")
	g.move(photo, sourcemutation.Trash)
	g.save(t, "snapshots/today/a.jpg", "a", 0)
	g.force(`UPDATE carlina.source_objects SET external_id = $1 WHERE mutation_state = 'trashed'`,
		source.IdentityOf(t, g.folder, "snapshots/today/a.jpg"))
	g.work(t)
	g.wantState(photo, "trashed completed")
	g.wantPhotos(t, map[string]string{"b.jpg": "b"})

	if err := os.Remove(filepath.Join(g.folder, trash, "a.jpg")); err != nil {
		t.Fatal(err)
	}
	g.work(t)
	g.wantState(photo, "active found")
	g.wantPhotos(t, map[string]string{"snapshots/today/a.jpg": "a", "b.jpg": "b"})
}

// Somebody who lets the gallery change a folder has to know whose photos are in it too.
func TestAFolderThatOtherLibrariesHaveToo(t *testing.T) {
	g := newGallery(t)
	for _, folder := range []string{"in/deeper", "inside"} {
		if err := os.MkdirAll(filepath.Join(g.folder, folder), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	var main string
	if err := g.pool.QueryRow(t.Context(), `SELECT name FROM carlina.libraries WHERE library_id = $1::uuid`, g.library).Scan(&main); err != nil {
		t.Fatal(err)
	}
	family, work, club := g.inAnotherLibrary(t, "Family", "/in"), g.inAnotherLibrary(t, "Work", "/in/deeper"), g.inAnotherLibrary(t, "Club", "/inside")
	want := func(session identity.Session, sourceID string, libraries ...string) {
		t.Helper()
		slices.Sort(libraries)
		bindings, err := g.sources.ListBindings(t.Context(), session)
		index := slices.IndexFunc(bindings, func(binding source.Binding) bool { return binding.ID == sourceID })
		if err != nil || index < 0 || !slices.Equal(bindings[index].AlsoIn, libraries) {
			t.Errorf("the folder is in other libraries: %+v, %v, want %v", bindings, err, libraries)
		}
	}
	want(g.session, g.server, "Family", "Work", "Club")
	want(g.session, family, main, "Work")
	want(g.session, work, main, "Family")
	want(g.session, club, main)
	want(g.session, g.nextcloud)
	if binding, err := g.sources.SetMayChange(t.Context(), g.session, club, true, "test"); err != nil || !slices.Equal(binding.AlsoIn, []string{main}) {
		t.Errorf("the answer to a permission: %+v, %v", binding, err)
	}

	// The names of other libraries are only for people who decide about the folder.
	want(g.person(t, "helper", "admin", "contributor"), g.server)
	want(g.person(t, "owner", "user", "owner"), g.server)
	program := g.session
	program.Program = &identity.Program{Name: "Program"}
	want(program, g.server)

	if err := g.sources.RevokeBinding(t.Context(), g.session, g.server, "test"); err != nil {
		t.Fatal(err)
	}
	want(g.session, family, "Work")
	want(g.session, club)
}
