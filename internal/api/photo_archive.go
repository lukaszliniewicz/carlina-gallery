package api

import (
	"archive/zip"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
)

const (
	archiveAddress = "/api/v1/photos/archive/"
	// The page follows the address at once.
	archiveWaits = 5 * time.Minute
	missingName  = "missing.txt"
)

// archives are the ZIP files that sessions have asked for, at most one each.
// Nothing is stored. The process remembers which photos they are, until the
// browser fetches them.
type archives struct {
	sync.Mutex
	waiting map[string]waitingArchive
	running map[string]bool
}

type waitingArchive struct {
	token  string
	until  time.Time
	photos []photolist.Original
}

var errArchiveRunning = errors.New("one download is still running")

// add returns the address for a list of photos. An earlier one that nobody has
// fetched ends.
func (archives *archives) add(sessionID string, now time.Time, photos []photolist.Original) (string, error) {
	archives.Lock()
	defer archives.Unlock()
	if archives.running[sessionID] {
		return "", errArchiveRunning
	}
	for id, waiting := range archives.waiting {
		if now.After(waiting.until) {
			delete(archives.waiting, id)
		}
	}
	token := rand.Text()
	archives.waiting[sessionID] = waitingArchive{token, now.Add(archiveWaits), photos}
	return archiveAddress + token, nil
}

// start returns the photos for an address, once. The caller says when it is done.
func (archives *archives) start(sessionID, token string, now time.Time) (photos []photolist.Original, done func(), found bool) {
	archives.Lock()
	defer archives.Unlock()
	waiting := archives.waiting[sessionID]
	if waiting.token == "" || waiting.token != token || now.After(waiting.until) || archives.running[sessionID] {
		return nil, nil, false
	}
	delete(archives.waiting, sessionID)
	archives.running[sessionID] = true
	return waiting.photos, func() {
		archives.Lock()
		defer archives.Unlock()
		delete(archives.running, sessionID)
	}, true
}

func registerPhotoArchiveRoutes(mux *routes, dependencies Dependencies) {
	archives := &archives{waiting: map[string]waitingArchive{}, running: map[string]bool{}}
	mux.HandleFunc("POST /api/v1/photos/archive", askAboutPhotos(dependencies,
		func(request *http.Request, session identity.Session, which photolist.Which) (any, error) {
			photos, err := dependencies.Photos.Originals(request.Context(), session.User.ID, which)
			if err != nil {
				return nil, err
			}
			answer := struct {
				// Address is missing if there is nothing that could be sent.
				Address string `json:"address,omitempty"`
				Photos  int    `json:"photos"`
				Bytes   int64  `json:"bytes"`
				// Unavailable counts the photos whose source cannot be reached now.
				Unavailable int `json:"unavailable,omitempty"`
				// PlaceWithheld counts those that are left out, because this person must
				// not know the place that is in the file.
				PlaceWithheld int `json:"place_withheld,omitempty"`
			}{Photos: len(photos)}
			for _, photo := range photos {
				answer.Bytes += photo.Bytes
				switch {
				case photo.PlaceWithheld:
					answer.PlaceWithheld++
				case photo.Unavailable:
					answer.Unavailable++
				}
			}
			if answer.Unavailable+answer.PlaceWithheld < answer.Photos {
				answer.Address, err = archives.add(session.ID, dependencies.Now(), photos)
			}
			return answer, err
		}))
	mux.HandleFunc("GET "+archiveAddress+"{token}", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		if request.Method != http.MethodGet { // HEAD would use up the address.
			writeError(writer, request, http.StatusMethodNotAllowed, "method_not_allowed", "this address only has a download")
			return
		}
		photos, done, found := archives.start(session.ID, request.PathValue("token"), dependencies.Now())
		if !found {
			writeError(writer, request, http.StatusNotFound, "archive_gone", "this download has been used or is too old, please start it again")
			return
		}
		defer done()
		headers := writer.Header()
		headers.Set("Content-Type", "application/zip")
		headers.Set("Cross-Origin-Resource-Policy", "same-origin")
		headers.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{
			"filename": "photos-" + dependencies.Now().UTC().Format(time.DateOnly) + ".zip"}))
		if err := sendArchive(writer, request, dependencies, session, photos); err != nil {
			dependencies.Logger.Warn("an archive of photos ended early", "request_id", requestID(request), "error", observability.Cause(err))
			// The browser has to see that the file is not complete.
			panic(http.ErrAbortHandler)
		}
	})
}

// sendArchive puts one original after the other into a ZIP file, as they are.
// Every photo is checked again when its turn comes. No connection to the database
// is held while the browser receives it.
func sendArchive(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, session identity.Session, photos []photolist.Original) error {
	receiver := &patientWriter{writer: writer, controller: http.NewResponseController(writer)}
	archive := zip.NewWriter(receiver)
	names, buffer := archiveNames{missingName: 1}, make([]byte, transferChunkBytes)
	var missing, withheld []string
	for _, photo := range photos {
		current, err := resolveOptionalSession(request, dependencies)
		if err != nil {
			return fmt.Errorf("check the session: %w", err)
		}
		if current.ID != session.ID {
			return errors.New("the session has ended")
		}
		one := request.Clone(request.Context())
		one.Header.Del("Range")
		one.SetPathValue("assetID", photo.ID)
		original, err := openGalleryOriginal(one, dependencies, session, catalog.ByteRange{})
		if err != nil {
			if request.Context().Err() != nil {
				return request.Context().Err()
			}
			if errors.Is(err, catalog.ErrPlaceWithheld) {
				withheld = append(withheld, photo.Name)
				continue
			}
			if !errors.Is(err, catalog.ErrNotFound) {
				dependencies.Logger.Warn("an original is missing in an archive", "request_id", requestID(request), "photo", photo.ID, "error", observability.Cause(err))
			}
			missing = append(missing, photo.Name)
			continue
		}
		name := names.next(original.Filename)
		entry, err := archive.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store, Modified: photo.Taken})
		if err != nil {
			original.Reader.Close() //nolint:errcheck
			return err
		}
		sent, err := io.CopyBuffer(entry, onlyReader{original.Reader}, buffer)
		original.Reader.Close() //nolint:errcheck
		if receiver.err != nil {
			return receiver.err
		}
		if err != nil || sent != original.Length {
			dependencies.Logger.Warn("an original broke off in an archive", "request_id", requestID(request), "photo", photo.ID, "error", observability.Cause(err))
			missing = append(missing, name+" (only the beginning is here)")
		}
	}
	var explanation []string
	if len(missing) > 0 {
		explanation = append(explanation, "These photos could not be read:\r\n\r\n"+strings.Join(missing, "\r\n")+"\r\n")
	}
	if len(withheld) > 0 {
		explanation = append(explanation, "These photos are left out, because their files say exactly where they were taken:\r\n\r\n"+
			strings.Join(withheld, "\r\n")+"\r\n")
	}
	if len(explanation) > 0 {
		entry, err := archive.CreateHeader(&zip.FileHeader{Name: missingName, Method: zip.Store, Modified: dependencies.Now()})
		if err != nil {
			return err
		}
		if _, err := io.WriteString(entry, strings.Join(explanation, "\r\n")); err != nil {
			return err
		}
	}
	return archive.Close()
}

// patientWriter gives the browser the same time for every piece, and remembers
// whether it is still there.
type patientWriter struct {
	writer     io.Writer
	controller *http.ResponseController
	err        error
}

func (receiver *patientWriter) Write(piece []byte) (int, error) {
	// Test recorders have no deadline to set.
	_ = receiver.controller.SetWriteDeadline(time.Now().Add(transferChunkTimeout))
	written, err := receiver.writer.Write(piece)
	if err != nil {
		receiver.err = err
	}
	return written, err
}

// onlyReader hides that a file could write itself all at once, which would have to
// happen before the deadline for one piece.
type onlyReader struct{ io.Reader }

// archiveNames are the names in an archive, in lower case, because many systems
// take a.jpg and A.JPG for the same file. Each has the last number that was added
// to it for another file of that name.
type archiveNames map[string]int

func (names archiveNames) next(name string) string {
	name = strings.Map(func(letter rune) rune {
		if letter < ' ' || strings.ContainsRune(`/\:*?"<>|`, letter) {
			return '_'
		}
		return letter
	}, name)
	if strings.Trim(name, ". ") == "" {
		name = "photo"
	}
	ending, wanted, unique := path.Ext(name), strings.ToLower(name), name
	for names[strings.ToLower(unique)] > 0 {
		names[wanted]++
		unique = fmt.Sprintf("%s (%d)%s", strings.TrimSuffix(name, ending), names[wanted], ending)
	}
	names[strings.ToLower(unique)] = 1
	return unique
}
