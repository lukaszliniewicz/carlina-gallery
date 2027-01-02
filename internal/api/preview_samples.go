package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/computer"
	"github.com/lukaszliniewicz/carlina-gallery/internal/importsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
)

const (
	samplesPath = "/api/v1/admin/settings/previews/samples"
	// samplesKept is how long somebody can look at the pictures. All that is lost then
	// can be made again.
	samplesKept = time.Hour
	samplesTime = 2 * time.Minute
	// maximumSamplesNot is far more photos than anybody compares.
	maximumSamplesNot = 1000
	// samplesTries is how many photos may have lost their files before the gallery gives up.
	samplesTries = 10
)

// PreviewSamples makes the pictures with which people compare the qualities.
type PreviewSamples interface {
	Make(context.Context, media.Original, media.PreviewFormat, []media.PreviewQuality) (media.Samples, error)
	// PNG converts a JPEG XL without loss.
	PNG(ctx context.Context, sample []byte) ([]byte, error)
}

type samplePicture struct {
	mediaType string
	contents  []byte
}

// sampleSet has the pictures of one photo, by the name in their addresses.
type sampleSet struct {
	photo    string
	pictures map[string]samplePicture
	end      *time.Timer
}

// keptSamples has the pictures of the last photo of every person in memory, in each
// format that the person has asked for.
type keptSamples struct {
	mutex sync.Mutex
	sets  map[string]map[media.PreviewFormat]*sampleSet // by the person
}

func (kept *keptSamples) keep(person, photo string, format media.PreviewFormat, pictures map[string]samplePicture) {
	kept.mutex.Lock()
	defer kept.mutex.Unlock()
	sets := kept.sets[person]
	if sets == nil {
		sets = map[media.PreviewFormat]*sampleSet{}
		kept.sets[person] = sets
	}
	for other, before := range sets {
		if other == format || before.photo != photo {
			before.end.Stop() // It would keep the pictures in memory for the rest of the hour.
			delete(sets, other)
		}
	}
	set := &sampleSet{photo: photo, pictures: pictures}
	set.end = time.AfterFunc(samplesKept, func() {
		kept.mutex.Lock()
		defer kept.mutex.Unlock()
		if kept.sets[person][format] == set {
			delete(kept.sets[person], format)
		}
	})
	sets[format] = set
}

func (kept *keptSamples) find(person, name string) (photo string, picture samplePicture, found bool) {
	kept.mutex.Lock()
	defer kept.mutex.Unlock()
	for _, set := range kept.sets[person] {
		if picture, found = set.pictures[name]; found {
			return set.photo, picture, true
		}
	}
	return "", samplePicture{}, false
}

type shownSample struct {
	Quality media.PreviewQuality `json:"quality,omitempty"`
	Address string               `json:"address"`
	Bytes   int                  `json:"bytes"`
}

type shownSamples struct {
	AssetID  string        `json:"asset_id"`
	Version  string        `json:"version"` // of the file
	Width    int           `json:"width"`
	Height   int           `json:"height"`
	Original shownSample   `json:"original"`
	Samples  []shownSample `json:"samples"`
}

func registerPreviewSampleRoutes(mux *routes, dependencies Dependencies) {
	kept := &keptSamples{sets: map[string]map[media.PreviewFormat]*sampleSet{}}
	var making sync.Mutex // One photo at a time for the whole gallery.

	mux.HandleFunc("POST "+samplesPath, func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireAdministrator(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		var wanted struct {
			Format media.PreviewFormat `json:"format"`
			// Quality is one with a number of its own, next to those with a name.
			Quality media.PreviewQuality `json:"quality"`
			AssetID string               `json:"asset_id"`
			Not     []string             `json:"not"`
		}
		if !decodeIdentityJSONWithLimit(writer, request, &wanted, 64<<10) {
			return
		}
		qualities := media.Qualities
		if wanted.Quality != "" {
			qualities = append(slices.Clone(qualities), wanted.Quality)
		}
		valid := (media.PreviewEncoding{Format: wanted.Format, Quality: media.QualityBalanced}).Valid() &&
			(wanted.Quality == "" || wanted.Quality.OwnNumber() > 0) &&
			(wanted.AssetID == "" || galleryUUIDPattern.MatchString(wanted.AssetID)) && len(wanted.Not) <= maximumSamplesNot
		for _, assetID := range wanted.Not {
			valid = valid && galleryUUIDPattern.MatchString(assetID)
		}
		if !valid {
			writeError(writer, request, http.StatusBadRequest, "invalid_preview_samples", "format must be jpeg or jxl, quality a number such as q72 or nothing, and asset_id and not must name photos")
			return
		}
		if !making.TryLock() {
			writeError(writer, request, http.StatusConflict, "busy", "the gallery is making samples for somebody else")
			return
		}
		defer making.Unlock()
		_ = http.NewResponseController(writer).SetWriteDeadline(time.Now().Add(samplesTime + 30*time.Second))
		ctx, cancel := context.WithTimeout(request.Context(), samplesTime)
		defer cancel()
		finish := keepInTouch(writer, request)
		defer finish()

		// The worker may be busy, so this stays within what it leaves to others.
		here, err := computer.Look(dependencies.Config.PreviewDirectory)
		if err != nil {
			dependencies.Logger.Warn("look at the computer", "request_id", requestID(request), "error", observability.Cause(err))
		}
		var photo string
		var original media.Original
		var made media.Samples
		for range samplesTries {
			if photo, original, err = dependencies.PreviewSettings.PhotoToCompare(ctx, session.User.ID, wanted.AssetID, wanted.Not, importsettings.MemoryOn(here).Waited); err != nil {
				break
			}
			one := request.Clone(ctx)
			one.Method = http.MethodGet
			one.SetPathValue("assetID", photo)
			var opened catalog.Delivery
			if opened, err = openGalleryOriginal(one, dependencies, session, catalog.ByteRange{}); err == nil {
				original.Reader = opened.Reader
				made, err = dependencies.PreviewSamples.Make(ctx, original, wanted.Format, qualities)
				opened.Reader.Close() //nolint:errcheck // Only read.
				break
			}
			if wanted.AssetID != "" || !errors.Is(err, catalog.ErrNotFound) {
				break
			}
			// Its file is gone or has changed since the last scan, so another one has its turn.
			wanted.Not = append(wanted.Not, photo)
		}
		finish()
		switch {
		case errors.Is(err, previews.ErrNotFound), errors.Is(err, catalog.ErrNotFound):
			writeError(writer, request, http.StatusNotFound, "no_photos", "there is no photo to compare")
			return
		case err != nil:
			dependencies.Logger.Error("make samples of previews", "request_id", requestID(request), "photo", photo, "error", observability.Cause(err), "cause", media.Cause(err))
			writeError(writer, request, http.StatusInternalServerError, "preview_samples_failed", "the samples could not be made")
			return
		}
		pictures := map[string]samplePicture{}
		add := func(quality media.PreviewQuality, mediaType string, contents []byte) shownSample {
			name := rand.Text()
			pictures[name] = samplePicture{mediaType, contents}
			return shownSample{Quality: quality, Address: samplesPath + "/" + name, Bytes: len(contents)}
		}
		answer := shownSamples{AssetID: photo, Version: original.SHA256, Width: made.Width, Height: made.Height, Original: add("", "image/png", made.Original)}
		for _, quality := range qualities {
			answer.Samples = append(answer.Samples, add(quality, "image/"+string(wanted.Format), made.Pictures[quality]))
		}
		kept.keep(session.User.ID, photo, wanted.Format, pictures)
		writeJSON(writer, http.StatusOK, answer)
	})

	mux.HandleFunc("GET "+samplesPath+"/{name}", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireAdministrator(writer, request, dependencies)
		if !ok {
			return
		}
		photo, picture, found := kept.find(session.User.ID, request.PathValue("name"))
		if found {
			// Since the pictures were made, the person may have lost the library or the photo.
			_, _, err := dependencies.PreviewSettings.PhotoToCompare(request.Context(), session.User.ID, photo, nil, 1)
			if found = err == nil; err != nil && !errors.Is(err, previews.ErrNotFound) {
				dependencies.Logger.Error("show a sample", "request_id", requestID(request), "photo", photo, "error", observability.Cause(err))
				writeError(writer, request, http.StatusInternalServerError, "preview_samples_failed", "the sample could not be shown")
				return
			}
		}
		if !found {
			writeError(writer, request, http.StatusNotFound, "sample_not_found", "this sample is not there any more")
			return
		}
		if picture.mediaType == "image/jxl" && !namesJXL(request) {
			converted, err := dependencies.PreviewSamples.PNG(request.Context(), picture.contents)
			if err != nil {
				dependencies.Logger.Error("convert a sample", "request_id", requestID(request), "error", observability.Cause(err), "cause", media.Cause(err))
				writeError(writer, request, http.StatusInternalServerError, "preview_samples_failed", "the sample could not be converted")
				return
			}
			picture = samplePicture{"image/png", converted}
		}
		headers := writer.Header()
		headers.Set("Vary", "Cookie, Accept")
		headers.Set("Cross-Origin-Resource-Policy", "same-origin")
		headers.Set("Content-Type", picture.mediaType)
		headers.Set("Content-Length", strconv.Itoa(len(picture.contents)))
		writer.WriteHeader(http.StatusOK)
		_, _ = sendBody(writer, bytes.NewReader(picture.contents), int64(len(picture.contents)))
	})
}
