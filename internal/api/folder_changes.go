package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photochanges"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

// folderRefusals say why a folder stays as it is, or why it does not although it should.
var folderRefusals = map[string]string{
	source.FolderNameTaken:     "something with this name is there already",
	source.FolderChosen:        "this is the folder that has been chosen for the library, so it stays where it is",
	source.FolderUsedElsewhere: "another library uses this folder, or one in it",
	source.FolderInsideItself:  "a folder cannot move into itself",
	source.FolderLeftOut:       "the rules of the library would show or hide other photos then",
	source.FolderBusy:          "something in this folder is still being uploaded, moved or deleted. Please try again in a minute",
	source.FolderTooLarge:      "there are too many files in this folder to delete it at once. Please begin with the folders in it",
	source.FolderOtherDrive:    "the gallery cannot move folders from one drive or one chosen folder to another",
	source.FolderNotConfirmed:  "please confirm how many photos and other files go to the trash",
	source.FolderInTrash:       "something in the folder changed at the last moment, and it could not go back, so it is in the trash",
}

func registerFolderRoutes(mux *routes, dependencies Dependencies) {
	mux.HandleFunc("POST /api/v1/folders", func(writer http.ResponseWriter, request *http.Request) {
		var body struct {
			In   string `json:"in"`
			Name string `json:"name"`
		}
		answerForFolder(writer, request, dependencies, http.StatusCreated, &body, func(ctx context.Context, session identity.Session) (any, error) {
			return dependencies.Sources.MakeFolder(ctx, session, body.In, body.Name, requestID(request))
		})
	})
	mux.HandleFunc("PATCH /api/v1/folders/{folderID}", func(writer http.ResponseWriter, request *http.Request) {
		var body struct {
			In   string `json:"in"`
			Name string `json:"name"`
		}
		answerForFolder(writer, request, dependencies, http.StatusOK, &body, func(ctx context.Context, session identity.Session) (any, error) {
			return dependencies.Sources.ChangeFolder(ctx, session, request.PathValue("folderID"), body.Name, body.In, requestID(request))
		})
	})
	mux.HandleFunc("POST /api/v1/folders/{folderID}/trash", func(writer http.ResponseWriter, request *http.Request) {
		var confirmed source.Confirmed
		answerForFolder(writer, request, dependencies, http.StatusOK, &confirmed, func(ctx context.Context, session identity.Session) (any, error) {
			return dependencies.Sources.TrashFolder(ctx, session, request.PathValue("folderID"), confirmed, requestID(request))
		})
	})
}

// answerForFolder goes on if nobody waits for the answer any more, because half of a move
// would have to be put right later.
func answerForFolder(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, status int, body any,
	change func(context.Context, identity.Session) (any, error),
) {
	noStore(writer)
	if !requireSourceService(writer, request, dependencies) {
		return
	}
	session, ok := requireSession(writer, request, dependencies)
	if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) || !decodeIdentityJSON(writer, request, body) {
		return
	}
	// Test recorders have no deadline to set.
	_ = http.NewResponseController(writer).SetWriteDeadline(time.Now().Add(maximumChangeTime + time.Minute))
	ctx, cancel := context.WithTimeout(context.WithoutCancel(request.Context()), maximumChangeTime)
	defer cancel()
	answer, err := change(ctx, session)
	if err != nil {
		writeFolderError(writer, request, dependencies, err)
		return
	}
	writeJSON(writer, status, answer)
}

// managesFiles says whether pages need their actions for files at all.
func managesFiles(request *http.Request, dependencies Dependencies) bool {
	if dependencies.Identity == nil || dependencies.Sources == nil {
		return false
	}
	manages, err := dependencies.Sources.ManagesFiles(request.Context())
	if err != nil {
		dependencies.Logger.Error("look for folders that may change", "request_id", requestID(request), "error", err)
	}
	return manages
}

func takeFolderBack(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, session identity.Session, change changelog.Entry) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(request.Context()), maximumChangeTime)
	defer cancel()
	if err := dependencies.Sources.TakeBackFolder(ctx, session, change, requestID(request)); err != nil {
		writeFolderError(writer, request, dependencies, err)
		return
	}
	writeJSON(writer, http.StatusOK, photochanges.Result{Refused: []photochanges.Refusal{}})
}

func writeFolderError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, err error) {
	refused, isRefused := errors.AsType[*source.FolderRefused](err)
	switch {
	case isRefused && refused.Reason == source.FolderNotConfirmed:
		writeJSON(writer, http.StatusConflict, struct {
			source.FolderContents
			Error map[string]any `json:"error"`
		}{refused.Contents, map[string]any{
			"code": refused.Reason, "message": folderRefusals[refused.Reason], "request_id": requestID(request),
		}})
	case isRefused:
		writeError(writer, request, http.StatusConflict, refused.Reason, folderRefusals[refused.Reason])
	case errors.Is(err, source.ErrForbidden):
		writeError(writer, request, http.StatusForbidden, "not_allowed", "you may not change this folder")
	case errors.Is(err, source.ErrNotFound):
		writeError(writer, request, http.StatusNotFound, "not_found", "this is gone, or you may not see it")
	case errors.Is(err, changelog.ErrChangedSince), errors.Is(err, changelog.ErrEnded):
		writeListError(writer, request, dependencies, err)
	default:
		writeSourceError(writer, request, dependencies, "change a folder", err)
	}
}
