package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
)

// samplesOfAPhoto takes the place of the database, of the store with the original and of
// the programs. Its pictures are words.
type samplesOfAPhoto struct {
	stubPreviews
	photo                string   // that is found
	gone                 []string // photos that are found before it, though nobody can open them
	opened               int
	wanted               string
	not                  []string
	openErr, makeErr     error
	closed               bool
	started, mayContinue chan struct{}
}

func (stub *samplesOfAPhoto) PhotoToCompare(_ context.Context, _, assetID string, not []string, memory int64) (string, media.Original, error) {
	stub.wanted, stub.not = assetID, not
	for _, gone := range stub.gone {
		if !slices.Contains(not, gone) && (assetID == "" || assetID == gone) {
			return gone, media.Original{}, nil
		}
	}
	if stub.photo == "" || memory < 1 {
		return "", media.Original{}, previews.ErrNotFound
	}
	return stub.photo, media.Original{SHA256: "of the original", Bytes: 8, Width: 6000, Height: 4000, Format: imageformat.FormatNEF}, nil
}

func (stub *samplesOfAPhoto) OpenOriginal(_ context.Context, _, assetID string, _ catalog.ByteRange) (catalog.Delivery, error) {
	stub.opened++
	if slices.Contains(stub.gone, assetID) {
		return catalog.Delivery{}, catalog.ErrNotFound
	}
	return catalog.Delivery{Reader: closeNotice{strings.NewReader("original"), &stub.closed}, Filename: assetID}, stub.openErr
}

type closeNotice struct {
	io.Reader
	closed *bool
}

func (notice closeNotice) Close() error { *notice.closed = true; return nil }

func (stub *samplesOfAPhoto) Make(_ context.Context, original media.Original, format media.PreviewFormat, qualities []media.PreviewQuality) (media.Samples, error) {
	if stub.started != nil {
		close(stub.started)
		<-stub.mayContinue
	}
	contents, err := io.ReadAll(original.Reader)
	if err != nil || string(contents) != "original" || original.Format != imageformat.FormatNEF {
		return media.Samples{}, errors.New("another photo")
	}
	pictures := map[media.PreviewQuality][]byte{}
	for _, quality := range qualities {
		pictures[quality] = []byte(string(quality) + " " + string(format))
	}
	return media.Samples{Width: 2560, Height: 1707, Original: []byte("lossless"), Pictures: pictures}, stub.makeErr
}

func (stub *samplesOfAPhoto) PNG(_ context.Context, sample []byte) ([]byte, error) {
	return append([]byte("PNG of "), sample...), nil
}

func samplesHandler(stub *samplesOfAPhoto, who *stubIdentityService, log io.Writer) http.Handler {
	return New(Dependencies{Identity: who, Gallery: stub, PreviewSettings: stub, PreviewSamples: stub, Logger: slog.New(slog.NewTextHandler(log, nil))})
}

func TestSamplesWithANumberOfTheirOwn(t *testing.T) {
	t.Parallel()
	handler := samplesHandler(&samplesOfAPhoto{photo: authTestUUID(20)}, authenticatedStub(identity.SystemRoleAdmin), io.Discard)
	for quality, want := range map[string]int{"q72": http.StatusOK, "fine": http.StatusBadRequest, "q49": http.StatusBadRequest, "q72,strip": http.StatusBadRequest} {
		response := serve(handler, authenticatedRequest(http.MethodPost, samplesPath, `{"format":"jxl","quality":"`+quality+`"}`, true))
		if response.Code != want {
			t.Errorf("%s: status=%d body=%s", quality, response.Code, response.Body)
		}
		if response.Code != http.StatusOK {
			continue
		}
		var made shownSamples
		if err := json.Unmarshal(response.Body.Bytes(), &made); err != nil || len(made.Samples) != 4 || made.Samples[3].Quality != "q72" || made.Samples[3].Bytes != len("q72 jxl") {
			t.Errorf("samples = %+v, %v", made, err)
		}
	}
	if len(media.Qualities) != 3 {
		t.Errorf("the own number has become a name: %v", media.Qualities)
	}
}

func TestSamplesOfAPhotoInEveryQuality(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		stub, who := &samplesOfAPhoto{photo: authTestUUID(20)}, authenticatedStub(identity.SystemRoleAdmin)
		handler := samplesHandler(stub, who, io.Discard)
		compare := func(format string) (made shownSamples) {
			t.Helper()
			response := serve(handler, authenticatedRequest(http.MethodPost, samplesPath, `{"format":"`+format+`","not":["`+authTestUUID(21)+`"]}`, true))
			if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &made) != nil {
				t.Fatalf("status=%d body=%s", response.Code, response.Body)
			}
			return made
		}
		show := func(address, accept string) (status int, mediaType, picture string) {
			request := authenticatedRequest(http.MethodGet, address, "", false)
			request.Header.Set("Accept", accept)
			response := serve(handler, request)
			if cached := response.Header().Get("Cache-Control"); cached != "no-store" {
				t.Errorf("%s: Cache-Control %q", address, cached)
			}
			return response.Code, response.Header().Get("Content-Type"), response.Body.String()
		}

		first := compare("jpeg")
		if first.AssetID != stub.photo || first.Version != "of the original" || first.Width != 2560 || first.Height != 1707 || first.Original.Bytes != 8 || !stub.closed || !slices.Equal(stub.not, []string{authTestUUID(21)}) {
			t.Errorf("samples = %+v, original closed %t, not %v", first, stub.closed, stub.not)
		}
		for index, quality := range media.Qualities {
			sample := first.Samples[index]
			want := string(quality) + " jpeg"
			if status, mediaType, picture := show(sample.Address, "*/*"); sample.Quality != quality || sample.Bytes != len(want) || status != http.StatusOK || mediaType != "image/jpeg" || picture != want {
				t.Errorf("%s: %+v, %d %s %q", quality, sample, status, mediaType, picture)
			}
		}
		if status, mediaType, picture := show(first.Original.Address, "*/*"); status != http.StatusOK || mediaType != "image/png" || picture != "lossless" {
			t.Errorf("original: %d %s %q", status, mediaType, picture)
		}

		second := compare("jxl").Samples[0].Address
		if _, mediaType, picture := show(second, "image/jxl,*/*;q=0.8"); mediaType != "image/jxl" || picture != "compact jxl" {
			t.Errorf("JPEG XL: %s %q", mediaType, picture)
		}
		if _, mediaType, picture := show(second, "image/webp,*/*;q=0.8"); mediaType != "image/png" || picture != "PNG of compact jxl" {
			t.Errorf("a browser without JPEG XL gets %s %q", mediaType, picture)
		}
		if status, _, picture := show(first.Samples[0].Address, "*/*"); status != http.StatusOK || picture != "compact jpeg" {
			t.Errorf("the other format of the same photo: status=%d, %q", status, picture)
		}
		compare("jpeg")
		if status, _, _ := show(first.Original.Address, "*/*"); status != http.StatusNotFound {
			t.Errorf("the pictures before: status=%d", status)
		}

		me := who.session.User.ID
		who.session.User.ID = authTestUUID(99)
		if status, _, _ := show(second, "image/jxl"); status != http.StatusNotFound {
			t.Errorf("for another administrator: status=%d", status)
		}
		who.session.User.ID, who.session.User.SystemRole = me, identity.SystemRoleUser
		if status, _, _ := show(second, "image/jxl"); status != http.StatusForbidden {
			t.Errorf("for somebody who is no administrator any more: status=%d", status)
		}
		who.session.User.SystemRole = identity.SystemRoleAdmin
		photo := stub.photo
		stub.photo = ""
		if status, _, picture := show(second, "image/jxl"); status != http.StatusNotFound || strings.Contains(picture, "compact") || stub.wanted != photo {
			t.Errorf("for somebody who may not see photo %s any more: status=%d, asked about %q", photo, status, stub.wanted)
		}
		stub.photo = photo

		time.Sleep(samplesKept - time.Second)
		if status, _, _ := show(second, "image/jxl"); status != http.StatusOK {
			t.Errorf("before the hour is over: status=%d", status)
		}
		time.Sleep(2 * time.Second)
		if status, _, _ := show(second, "image/jxl"); status != http.StatusNotFound {
			t.Errorf("after an hour: status=%d", status)
		}
	})
}

func TestOnlyTheLastSamplesStayInMemory(t *testing.T) {
	t.Parallel()
	kept := &keptSamples{sets: map[string]map[media.PreviewFormat]*sampleSet{}}
	var freed atomic.Int32
	const times = 5
	for photo := range times {
		contents := make([]byte, 1<<20)
		runtime.AddCleanup(&contents[0], func(int) { freed.Add(1) }, 0)
		// Another photo takes the place of the one before, in whatever format that was.
		kept.keep("somebody", strconv.Itoa(photo), media.PreviewFormats[photo%2], map[string]samplePicture{"one": {"image/png", contents}})
	}
	for deadline := time.Now().Add(10 * time.Second); freed.Load() < times-1 && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		runtime.GC()
	}
	if _, _, found := kept.find("somebody", "one"); !found || freed.Load() != times-1 {
		t.Errorf("%d of %d pictures are free, the last one is there: %t", freed.Load(), times, found)
	}
}

func TestSamplesThatCannotBeMade(t *testing.T) {
	t.Parallel()
	photo := authTestUUID(20)
	for name, test := range map[string]struct {
		role, body string
		noCSRF     bool
		stub       samplesOfAPhoto
		status     int
		code       string
	}{
		"a member":            {identity.SystemRoleUser, `{"format":"jpeg"}`, false, samplesOfAPhoto{photo: photo}, http.StatusForbidden, "administrator_required"},
		"no CSRF token":       {identity.SystemRoleAdmin, `{"format":"jpeg"}`, true, samplesOfAPhoto{photo: photo}, http.StatusForbidden, "csrf_validation_failed"},
		"another format":      {identity.SystemRoleAdmin, `{"format":"webp"}`, false, samplesOfAPhoto{photo: photo}, http.StatusBadRequest, "invalid_preview_samples"},
		"no format":           {identity.SystemRoleAdmin, `{}`, false, samplesOfAPhoto{photo: photo}, http.StatusBadRequest, "invalid_preview_samples"},
		"not an ID":           {identity.SystemRoleAdmin, `{"format":"jpeg","asset_id":"one"}`, false, samplesOfAPhoto{photo: photo}, http.StatusBadRequest, "invalid_preview_samples"},
		"not an ID in not":    {identity.SystemRoleAdmin, `{"format":"jpeg","not":["one"]}`, false, samplesOfAPhoto{photo: photo}, http.StatusBadRequest, "invalid_preview_samples"},
		"no photos":           {identity.SystemRoleAdmin, `{"format":"jpeg"}`, false, samplesOfAPhoto{}, http.StatusNotFound, "no_photos"},
		"its original is out": {identity.SystemRoleAdmin, `{"format":"jpeg"}`, false, samplesOfAPhoto{photo: photo, openErr: catalog.ErrNotFound}, http.StatusNotFound, "no_photos"},
		"it cannot be read":   {identity.SystemRoleAdmin, `{"format":"jpeg"}`, false, samplesOfAPhoto{photo: photo, makeErr: errors.New("no memory")}, http.StatusInternalServerError, "preview_samples_failed"},
	} {
		var log bytes.Buffer
		response := serve(samplesHandler(&test.stub, authenticatedStub(test.role), &log), authenticatedRequest(http.MethodPost, samplesPath, test.body, !test.noCSRF))
		if response.Code != test.status || !strings.Contains(response.Body.String(), `"`+test.code+`"`) {
			t.Errorf("%s: status=%d body=%s", name, response.Code, response.Body)
		}
		if logged := strings.Contains(log.String(), "level=ERROR"); logged != (test.status == http.StatusInternalServerError) {
			t.Errorf("%s: log = %s", name, log.String())
		}
	}
}

func TestSamplesOfAPhotoWhoseFileIsStillThere(t *testing.T) {
	t.Parallel()
	gone := make([]string, 30)
	for index := range gone {
		gone[index] = authTestUUID(100 + index)
	}
	for name, test := range map[string]struct {
		body           string
		gone           []string
		status, opened int
	}{
		"some cannot be opened":        {`{"format":"jpeg","not":["` + gone[0] + `"]}`, gone[:4], http.StatusOK, 4},
		"no end to it":                 {`{"format":"jpeg"}`, gone, http.StatusNotFound, 10},
		"this one, and no other photo": {`{"format":"jpeg","asset_id":"` + gone[0] + `"}`, gone, http.StatusNotFound, 1},
	} {
		stub := &samplesOfAPhoto{photo: authTestUUID(20), gone: test.gone}
		response := serve(samplesHandler(stub, authenticatedStub(identity.SystemRoleAdmin), io.Discard), authenticatedRequest(http.MethodPost, samplesPath, test.body, true))
		if response.Code != test.status || stub.opened != test.opened {
			t.Errorf("%s: status=%d, %d photos opened, body=%s", name, response.Code, stub.opened, response.Body)
		}
	}
}

func TestSamplesAreMadeForOnePersonAtATime(t *testing.T) {
	t.Parallel()
	stub := &samplesOfAPhoto{photo: authTestUUID(20), started: make(chan struct{}), mayContinue: make(chan struct{})}
	handler := samplesHandler(stub, authenticatedStub(identity.SystemRoleAdmin), io.Discard)
	ask := func() (int, string) {
		response := serve(handler, authenticatedRequest(http.MethodPost, samplesPath, `{"format":"jpeg"}`, true))
		return response.Code, response.Body.String()
	}
	done := make(chan int)
	go func() { status, _ := ask(); done <- status }()
	<-stub.started
	if status, body := ask(); status != http.StatusConflict || !strings.Contains(body, `"busy"`) {
		t.Errorf("meanwhile: status=%d body=%s", status, body)
	}
	close(stub.mayContinue)
	if status := <-done; status != http.StatusOK {
		t.Errorf("the first one: status=%d", status)
	}
	stub.started = nil
	if status, body := ask(); status != http.StatusOK {
		t.Errorf("afterwards: status=%d body=%s", status, body)
	}
}
