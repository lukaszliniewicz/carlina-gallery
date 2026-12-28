package api

import (
	"cmp"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/lukaszliniewicz/carlina-gallery/internal/upload"
)

type uploadInput struct {
	Library string       `json:"library,omitempty" jsonschema:"ID, if there are several"`
	Folder  string       `json:"folder,omitempty" jsonschema:"ID of a folder in Nextcloud. Without it, the gallery keeps the files itself"`
	Files   []uploadFile `json:"files" jsonschema:"up to 50"`
}

type uploadFile struct {
	Name   string `json:"name" jsonschema:"with its extension"`
	SHA256 string `json:"sha256,omitempty" jsonschema:"With it, you learn if the file is there already"`
}

type preparedFile struct {
	Name string `json:"name"`
	// Photo is the ID of the photo with this file, if there is one.
	Photo   string `json:"photo,omitempty"`
	Address string `json:"address,omitempty"`
	Key     string `json:"idempotency_key,omitempty"`
}

const filesAtOnce = 50

func prepareUpload(visit *visit, input uploadInput) ([]mcp.Content, error) {
	if len(input.Files) == 0 || len(input.Files) > filesAtOnce {
		return nil, fmt.Errorf("say which files, up to %d at a time", filesAtOnce)
	}
	var places struct {
		Destinations []upload.Destination
		Limits       struct {
			MaxBytes       int64 `json:"max_bytes"`
			MaxConcurrency int   `json:"max_concurrency"`
		}
	}
	if err := visit.ask(http.MethodGet, "/api/v1/uploads/destinations", nil, &places); err != nil {
		return nil, err
	}
	if len(places.Destinations) == 0 {
		return nil, errors.New("this person cannot add photos anywhere")
	}
	to, ok := input.destination(places.Destinations)
	if !ok {
		content, err := data(places.Destinations)
		return append(saying("Nothing is prepared yet. Say where the files go, with one of these libraries and folders."), content...), err
	}

	var hashes []string
	for index := range input.Files {
		hash := &input.Files[index].SHA256
		if *hash = strings.ToLower(*hash); *hash != "" {
			hashes = append(hashes, *hash)
		}
	}
	var known struct{ Photos map[string]string }
	if hashes != nil {
		if err := visit.ask(http.MethodPost, "/api/v1/uploads/known", map[string]any{"library": to.Library, "sha256": hashes}, &known); err != nil {
			return nil, err
		}
	}
	gallery := cmp.Or(canonicalOrigin(visit.dependencies.Config.PublicURL), requestOrigin(visit.request))
	files, there := make([]preparedFile, len(input.Files)), 0
	for index, file := range input.Files {
		files[index] = preparedFile{Name: file.Name, Photo: known.Photos[file.SHA256]}
		if files[index].Photo != "" {
			there++
			continue
		}
		where := url.Values{"library": {to.Library}, "filename": {file.Name}}
		if to.Folder != "" {
			where.Set("folder", to.Folder)
		}
		files[index].Address, files[index].Key = gallery+"/api/v1/uploads?"+where.Encode(), rand.Text()
	}
	content, err := data(map[string]any{"files": files})
	if err != nil || there == len(files) {
		return append(saying("All of these files are in the gallery already, as these photos."), content...), err
	}
	text := fmt.Sprintf("POST each file as the body of a request to its address, with the same Authorization header as this server, Content-Type: application/octet-stream, and its key in the header Idempotency-Key. "+
		"A file has up to %d bytes, and %d can be on their way at the same time. After 202, GET %s/api/v1/uploads/ with the upload_id says when the state is ready. "+
		"If no answer comes, send the file again with the same key.", places.Limits.MaxBytes, places.Limits.MaxConcurrency, gallery)
	if there > 0 {
		text += " Those with a photo are in the gallery already."
	}
	return append(saying("%s", text), content...), nil
}

// destination is where the files go, if that is clear.
func (input uploadInput) destination(offered []upload.Destination) (upload.Destination, bool) {
	var fitting []upload.Destination
	for _, one := range offered {
		if input.Library != "" && one.Library != input.Library || (one.Folder == "") != (input.Folder == "") {
			continue
		}
		if one.Folder == input.Folder && input.Folder != "" {
			return one, true
		}
		fitting = append(fitting, one)
	}
	// The folder is perhaps one below those that are offered.
	if len(fitting) == 0 || slices.ContainsFunc(fitting, func(one upload.Destination) bool { return one.Library != fitting[0].Library }) {
		return upload.Destination{}, false
	}
	return upload.Destination{Library: fitting[0].Library, Folder: input.Folder}, true
}
