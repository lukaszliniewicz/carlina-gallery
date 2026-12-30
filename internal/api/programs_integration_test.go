//go:build integration

package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/albums"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/consents"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/faces"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/importsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mapsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
	peopleinphotos "github.com/lukaszliniewicz/carlina-gallery/internal/people"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photochanges"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/queue"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
	"github.com/lukaszliniewicz/carlina-gallery/internal/upload"
)

// realGallery is a gallery with a database, in which a manager is signed in and has
// connected a program. There is a photo of the gallery itself and one in a folder.
type realGallery struct {
	*testsupport.Gallery
	pool          *pgxpool.Pool
	handler       http.Handler
	manager       string
	key           string
	own, inFolder testsupport.Photo
	previews      []string
	// folder has the files of the gallery, and photos those that people can add.
	folder, photos string
	sources        *source.Coordinator
}

func newRealGallery(t testing.TB, scopes ...identity.Scope) *realGallery {
	t.Helper()
	pool, err := database.Open(t.Context(), testdb.URL(t), database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	folder := t.TempDir()
	gallery := &realGallery{Gallery: testsupport.NewGallery(t, pool, "photos"), pool: pool, folder: folder, photos: t.TempDir()}
	gallery.own = gallery.AddPhoto(t, testsupport.Original{Name: "own.jpg", ObjectKey: "originals/own.jpg", Bytes: 8, Width: 60, Height: 40})
	if err := errors.Join(os.MkdirAll(filepath.Join(folder, "originals"), 0o750),
		os.WriteFile(filepath.Join(folder, "originals", "own.jpg"), []byte("original"), 0o600)); err != nil {
		t.Fatal(err)
	}
	gallery.inFolder = gallery.AddFolderPhoto(t, testsupport.Original{Name: "folder.jpg", SHA256: strings.Repeat("b", 64), Width: 60, Height: 40})
	for _, photo := range []testsupport.Photo{gallery.own, gallery.inFolder} {
		preview := gallery.AddPreview(t, photo, "medium")
		testsupport.WritePreviewFile(t, folder, preview, "medium")
		gallery.previews = append(gallery.previews, preview)
	}
	gallery.manager = gallery.AddMember(t, "manager", "manager")
	session := gallery.SignIn(t, gallery.manager)
	testsupport.Exec(t, pool, `UPDATE carlina.sessions SET token_hash = $2, csrf_hash = $3 WHERE session_id = $1::uuid`,
		session.SessionID, authTestHash(authTestSecret(2)), authTestHash(authTestSecret(1)))
	// The gallery only offers folders that are there when it starts.
	for _, name := range []string{"photos/ours.jpg", "archive/2024/sea.jpg", "archive/2024/Screenshots/one.png", "archive/Phone/Screenshots/two.png", "archive/Garage/camera.jpg"} {
		path := filepath.Join(gallery.photos, filepath.FromSlash(name))
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o750), os.WriteFile(path, []byte("\xff\xd8\xff\xe0"+name), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	gallery.handler, gallery.key, gallery.sources = connectToDatabase(t, pool, folder, gallery.photos, gallery.manager, session.SessionID, scopes)
	return gallery
}

// connectToDatabase returns the gallery in front of a database, and the key of a
// program that a person has connected in a session. With a key for the settings, the
// person is an administrator and owns the library.
func connectToDatabase(t testing.TB, pool *pgxpool.Pool, folder, photos, userID, sessionID string, scopes []identity.Scope) (handler http.Handler, key string, sources *source.Coordinator) {
	t.Helper()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	hasher, err := identity.NewArgon2idHasher(identity.Argon2Parameters{Memory: 19 * 1024, Iterations: 2, Parallelism: 1, SaltLength: 16, KeyLength: 32})
	check(err)
	people, err := identity.NewWithOptions(pool, hasher, identity.SessionPolicy{
		IdleTimeout: time.Hour, AbsoluteTimeout: time.Hour, PasswordConcurrency: 1, LoginFailureLimit: 3, LoginLockDuration: time.Minute},
		identity.RepositoryOptions{ManagedOriginalStoreKey: "photos", PreviewStoreKey: "previews"})
	check(err)
	jobRepository, err := jobs.New(pool, jobs.Options{})
	check(err)
	moves, err := sourcemutation.NewRepository(pool, jobRepository)
	check(err)
	tagRepository, err := tags.NewRepository(pool)
	check(err)
	store, err := storage.NewLocalStore("photos", folder)
	check(err)
	browser, err := catalog.NewBrowserCatalog(pool, []storage.ObjectStore{store}, nil)
	check(err)
	files, err := catalog.New(pool)
	check(err)
	ingestor, err := catalog.NewIngestor(files, store)
	check(err)
	uploads, err := upload.NewWithOptions(pool, ingestor, upload.Options{})
	check(err)
	_, err = pool.Exec(t.Context(), `UPDATE carlina.users SET programs = TRUE WHERE user_id = $1::uuid`, userID)
	check(err)
	person := identity.User{ID: userID}
	if slices.Contains(scopes, identity.ScopeAdmin) {
		person.SystemRole = identity.SystemRoleAdmin
		_, err = pool.Exec(t.Context(), `
			WITH administrator AS (UPDATE carlina.users SET system_role = 'admin' WHERE user_id = $1::uuid)
			UPDATE carlina.library_memberships SET role = 'owner' WHERE user_id = $1::uuid`, userID)
		check(err)
	}
	_, key, err = people.ConnectProgram(t.Context(), identity.Session{ID: sessionID, User: person}, "Claude", scopes, 90, "test")
	check(err)
	lists, logger := photolist.New(pool), slog.New(slog.DiscardHandler)
	offered, err := source.LoadPhotoDirectory(photos, folder)
	check(err)
	sourceRepository, err := source.NewRepository(pool)
	check(err)
	sources, err = source.NewCoordinatorWithOptions(sourceRepository, people, nil, source.CoordinatorOptions{LocalRoots: offered})
	check(err)
	changes := photochanges.New(pool, lists, moves, tagRepository, logger)
	pictures, records := previews.New(pool, jobRepository), settings.NewRecords(pool)
	searching, err := search.NewRepository(pool, jobRepository)
	check(err)
	_, err = pool.Exec(t.Context(), `INSERT INTO carlina.settings (topic, value) VALUES ('importing', '{"largest_file_bytes":1048576}')`)
	check(err)
	return New(Dependencies{Identity: people, Sources: sources, Nextcloud: &stubNextcloudService{}, Photos: lists, Gallery: browser, Logger: logger, Albums: albums.NewRepository(pool), ChangeLog: changelist.New(pool), People: peopleinphotos.New(pool),
		PhotoChanges: changes, Tags: tagRepository, Queue: queue.New(pool, lists, changes), AISettings: &stubAISettings{}, Consents: consents.New(pool),
		Uploads: uploads, ImportSettings: importsettings.New(records), Settings: records, MapSettings: mapsettings.New(records), PreviewSettings: pictures,
		FaceSettings: faces.NewService(faces.New(pool, jobRepository, pictures), t.TempDir()), NextcloudSettings: nextcloudsettings.New(records, people), LibrarySearch: searching,
		Admin: people, TimeZones: people, Config: config.Config{PreviewDirectory: folder}}), key, sources
}

// connect connects another program of the person, and returns its key.
func (gallery *realGallery) connect(t testing.TB, name string, scopes ...identity.Scope) (id, key string) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"name": name, "scopes": scopes, "days": 30})
	if err != nil {
		t.Fatal(err)
	}
	var connected struct{ ID, Key string }
	response := gallery.send("", http.MethodPost, "/api/v1/account/programs", string(body))
	if err := json.Unmarshal(response.Body.Bytes(), &connected); err != nil || connected.Key == "" {
		t.Fatalf("connect: %d %s", response.Code, response.Body)
	}
	return connected.ID, connected.Key
}

// answers asks the same as a browser and as a program.
func (gallery *realGallery) answers(method, address, body string) (browser, program string) {
	anyRequest := regexp.MustCompile(`"request_id":"\w*"`)
	ask := func(request *http.Request) string {
		response := httptest.NewRecorder()
		gallery.handler.ServeHTTP(response, request)
		return response.Result().Status + " " + anyRequest.ReplaceAllString(response.Body.String(), "")
	}
	request := programRequest(method, address, body)
	request.Header.Set("Authorization", "Bearer "+gallery.key)
	return ask(authenticatedRequest(method, address, body, true)), ask(request)
}

// Whatever takes something away from a person takes it away from their programs,
// and both get the same answer.
func TestAProgramLosesWhatItsPersonLoses(t *testing.T) {
	for name, test := range map[string]struct {
		lose string
		// signedOut says that nothing is left at all.
		signedOut bool
	}{
		"nothing":                         {"", false},
		"the library":                     {`UPDATE carlina.library_memberships SET state = 'revoked', revoked_at = now() WHERE user_id = $1::uuid`, false},
		"the right to change photos":      {`UPDATE carlina.library_memberships SET role = 'viewer' WHERE user_id = $1::uuid`, false},
		"the source of a photo":           {`UPDATE carlina.source_bindings SET state = 'revoked' WHERE $1 <> ''`, false},
		"the folder, not chosen any more": {`UPDATE carlina.source_selection_decisions SET action = 'exclude' WHERE $1 <> ''`, false},
		"the account":                     {`UPDATE carlina.users SET state = 'disabled', disabled_at = now() WHERE user_id = $1::uuid`, true},
		"the password":                    {`UPDATE carlina.users SET auth_revision = auth_revision + 1 WHERE user_id = $1::uuid`, true},
		"both sessions":                   {`UPDATE carlina.sessions SET revoked_at = now(), revocation_reason = 'test' WHERE user_id = $1::uuid`, true},
		"the time": {`UPDATE carlina.sessions SET created_at = now() - interval '2 days', last_seen_at = now() - interval '1 day', rotated_at = now() - interval '1 day',
			idle_expires_at = now() - interval '1 second', absolute_expires_at = now() - interval '1 second' WHERE user_id = $1::uuid`, true},
	} {
		t.Run(name, func(t *testing.T) {
			gallery := newRealGallery(t, identity.Scopes[:len(identity.Scopes)-2]...)
			anna, face := gallery.AddPerson(t, "Anna"), ""
			for _, photo := range []testsupport.Photo{gallery.own, gallery.inFolder} {
				face = gallery.AddFace(t, photo, anna, 0)
			}
			testsupport.WriteFaceFile(t, gallery.folder, face)
			asked := [][3]string{{http.MethodGet, "/api/v1/people"}, {http.MethodGet, "/api/v1/people/" + anna}, {http.MethodGet, "/api/v1/faces/" + face + "/picture"},
				{http.MethodGet, "/api/v1/photos?limit=10"}, {http.MethodGet, "/api/v1/albums"}, {http.MethodGet, "/api/v1/folders"}}
			for index, photo := range []testsupport.Photo{gallery.own, gallery.inFolder} {
				asked = append(asked, [][3]string{
					{http.MethodGet, "/api/v1/photos/" + photo.AssetID},
					{http.MethodGet, "/api/v1/previews/" + gallery.previews[index]},
					{http.MethodPost, "/api/v1/photos/summary", `{"photos":["` + photo.AssetID + `"]}`},
					{http.MethodPost, "/api/v1/photos/changes", `{"photos":["` + photo.AssetID + `"],"change":{"remove_tags":["None"]}}`},
				}...)
			}
			asked = append(asked, [3]string{http.MethodGet, "/api/v1/gallery/assets/" + gallery.own.AssetID + "/original"})
			var before []string
			for _, one := range asked {
				browser, program := gallery.answers(one[0], one[1], one[2])
				if !strings.HasPrefix(browser, "200") || browser != program {
					t.Fatalf("%s:\nthe browser gets %s\nthe program %s", one[1], browser, program)
				}
				before = append(before, browser)
			}
			if test.lose == "" {
				return
			}
			testsupport.Change(t, gallery.pool, func(ctx context.Context, tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
					return err
				}
				_, err := tx.Exec(ctx, test.lose, gallery.manager)
				return err
			})
			different := 0
			for index, one := range asked {
				browser, program := gallery.answers(one[0], one[1], one[2])
				if browser != program || test.signedOut && !strings.HasPrefix(program, "401") {
					t.Errorf("%s:\nthe browser gets %s\nthe program %s", one[1], browser, program)
				}
				if browser != before[index] {
					different++
				}
			}
			if different == 0 {
				t.Error("nothing is different")
			}
		})
	}
}

// Only a program whose key is for the list of tags adds to it.
func TestAProgramMakesNewTagsOnlyWithTheRightTo(t *testing.T) {
	for _, test := range []struct {
		scopes []identity.Scope
		want   string
	}{
		{[]identity.Scope{identity.ScopeOrganise}, `"reason":"new_tag"`},
		{[]identity.Scope{identity.ScopeOrganise, identity.ScopeTagList}, `"changed":1`},
	} {
		gallery := newRealGallery(t, test.scopes...)
		request := programRequest(http.MethodPost, "/api/v1/photos/changes", `{"photos":["`+gallery.own.AssetID+`"],"change":{"add_tags":["Lighthouse"]}}`)
		request.Header.Set("Authorization", "Bearer "+gallery.key)
		response := httptest.NewRecorder()
		gallery.handler.ServeHTTP(response, request)
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), test.want) {
			t.Errorf("with %q: status %d, %s", test.scopes, response.Code, response.Body)
		}
	}
}
