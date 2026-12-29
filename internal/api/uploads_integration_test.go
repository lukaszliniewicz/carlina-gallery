//go:build integration

package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/changelist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
	"github.com/lukaszliniewicz/carlina-gallery/internal/upload"
)

func TestWhatAProgramUploadsIsInTheLog(t *testing.T) {
	gallery := newRealGallery(t, identity.ScopeFiles)
	session := connect(t, gallery.handler, gallery.key)
	var picture bytes.Buffer
	if err := png.Encode(&picture, image.NewGray(image.Rect(0, 0, 6, 4))); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(picture.Bytes())
	prepare := func() preparedFile {
		t.Helper()
		text, _, _ := use(t, session, "prepare_upload", map[string]any{"files": []any{map[string]any{"name": "Zielone łąki.png", "sha256": hex.EncodeToString(sum[:])}}})
		_, inside, _ := strings.Cut(text, dataBegins)
		var answer struct{ Files []preparedFile }
		if err := json.Unmarshal([]byte(strings.TrimSuffix(strings.TrimSpace(inside), dataEnds)), &answer); err != nil || len(answer.Files) != 1 {
			t.Fatalf("an address: %v, %s", err, text)
		}
		return answer.Files[0]
	}
	send := func(request *http.Request, file preparedFile) (sent upload.Status) {
		t.Helper()
		request.Header.Set("Content-Type", "application/octet-stream")
		request.Header.Set("Idempotency-Key", file.Key)
		response := httptest.NewRecorder()
		gallery.handler.ServeHTTP(response, request)
		if err := json.Unmarshal(response.Body.Bytes(), &sent); err != nil || response.Code != http.StatusAccepted || sent.AssetID == "" {
			t.Fatalf("a file: %d %s", response.Code, response.Body)
		}
		return sent
	}
	log := func(want string) (latest changelist.Change) {
		t.Helper()
		var said []string
		for _, change := range gallery.changes(t, "") {
			said = append(said, fmt.Sprint(change.About, " ", string(change.Change), " ", change.Photos, " ", change.Undo))
			latest = change
		}
		if got := strings.Join(said, ", "); got != want {
			t.Errorf("the log says %s, want %s", got, want)
		}
		return latest
	}

	file := prepare()
	address, err := url.Parse(file.Address)
	if err != nil {
		t.Fatal(err)
	}
	send(authenticatedRequest(http.MethodPost, address.RequestURI(), picture.String(), true), preparedFile{Key: "of the person"})
	log("")
	program := func() *http.Request {
		request := programRequest(http.MethodPost, address.RequestURI(), picture.String())
		request.Header.Set("Authorization", "Bearer "+gallery.key)
		return request
	}
	const entry = `file {"name":"Zielone łąki.png","what":"created"} 1 `
	sent := send(program(), file)
	log(entry + "possible")
	if again := send(program(), file); again.UploadID != sent.UploadID || again.AssetID != sent.AssetID {
		t.Errorf("the same file again: %+v, first %+v", again, sent)
	}
	change := log(entry + "possible")
	if sent.Filename != "Zielone łąki.png" {
		t.Errorf("the name has become %s", sent.Filename)
	}

	// A worker reads the file. Until then, there is nothing that could go to the trash.
	undo := func(want string) {
		t.Helper()
		if text, _, _ := use(t, session, "undo_change", map[string]any{"change": change.ID}); !strings.Contains(text, want) {
			t.Errorf("taking it back: %s, want %s", text, want)
		}
	}
	undo("nothing of this can be taken back")
	testsupport.Exec(t, gallery.pool, `
		WITH its_job AS (UPDATE carlina.jobs SET state = 'succeeded', finished_at = clock_timestamp() WHERE job_id = $2::uuid)
		UPDATE carlina.asset_revisions SET state = 'ready', width = 6, height = 4, source_width = 6, source_height = 4, orientation = 1,
			inspection_version = 'test', inspected_at = clock_timestamp()
		WHERE asset_id = $1::uuid`, sent.AssetID, sent.JobID)
	if known := prepare(); known.Photo != sent.AssetID || known.Address != "" {
		t.Errorf("a file that is there: %+v, want %s", known, sent.AssetID)
	}

	// Somebody has put another file in its place, which is not the program's to take away.
	own := gallery.query(t, `SELECT current_revision_id::text FROM carlina.assets WHERE asset_id = '`+sent.AssetID+`'`)
	gallery.ReplaceOriginal(t, sent.AssetID, testsupport.Original{Name: "Zielone łąki.png", ObjectKey: "originals/other", SHA256: strings.Repeat("b", 64)})
	undo("nothing of this can be taken back")
	log(entry + "possible")
	testsupport.Exec(t, gallery.pool, `UPDATE carlina.assets SET current_revision_id = $2::uuid WHERE asset_id = $1::uuid`, sent.AssetID, own)
	undo(`{"changed":1}`)
	log(entry + "done")
	if gone := prepare(); gone.Photo != "" || gone.Address == "" {
		t.Errorf("a file in the trash: %+v", gone)
	}
}

// Nextcloud has the file before the gallery has the photo, which a worker makes.
func TestTheLogWaitsForAPhotoFromNextcloud(t *testing.T) {
	gallery := newRealGallery(t, identity.ScopeFiles)
	upload := gallery.query(t, `
		INSERT INTO carlina.upload_intents (actor_user_id, actor_session_id, library_id, membership_revision, destination_kind, destination_id, source_binding_id,
			filename, declared_media_type, state, idempotency_key, remote_transport, spool_token, remote_upload_id, remote_final_path, remote_outcome)
		SELECT program.user_id, program.session_id, file.library_id, 1, 'nextcloud_dav', 'nextcloud_dav:test', file.source_binding_id,
			'sea.jpg', 'image/jpeg', 'publishing', 'one', 'ordinary', repeat('a', 43), repeat('b', 43), '/Photos/sea.jpg', 'pending'
		FROM carlina.source_assets AS file, carlina.sessions AS program WHERE program.kind = 'program'
		RETURNING upload_id::text`)
	for _, step := range []struct{ change, want string }{
		{`state = 'publishing'`, "[]"},
		{`state = 'reconciling', remote_outcome = 'verified', remote_etag = '1'`, `[{"name":"sea.jpg","what":"created"} 0 impossible]`},
		{`source_object_id = found.source_object_id, materialization_id = found.materialization_id`, `[{"name":"sea.jpg","what":"created"} 0 impossible]`},
		{`state = 'inspecting', asset_id = found.asset_id, revision_id = found.revision_id, job_id = found.inspection_job_id`, `[{"name":"sea.jpg","what":"created"} 1 possible]`},
		{`state = 'ready', completed_at = now()`, `[{"name":"sea.jpg","what":"created"} 1 possible]`},
	} {
		testsupport.Exec(t, gallery.pool, `UPDATE carlina.upload_intents SET `+step.change+` FROM carlina.source_materializations AS found WHERE upload_id = $1::uuid`, upload)
		said := []string{}
		for _, change := range gallery.changes(t, "") {
			said = append(said, fmt.Sprint(string(change.Change), " ", change.Photos, " ", change.Undo))
		}
		if fmt.Sprint(said) != step.want {
			t.Errorf("after %s: %s, want %s", step.change, said, step.want)
		}
	}
	if sample := gallery.changes(t, "")[0].Sample; len(sample) != 1 || sample[0].ID != gallery.inFolder.AssetID {
		t.Errorf("the photo of the entry is %+v", sample)
	}
}
