package api

import (
	"context"
	"net/http"
	"net/url"

	"github.com/lukaszliniewicz/carlina-gallery/internal/changelist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photochanges"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
)

// ChangeLog knows what programs have changed. A person sees what their own programs
// have done, also an administrator, and a program what it has done itself.
type ChangeLog interface {
	Page(ctx context.Context, actor changelog.Actor, before string) (changelist.Page, error)
	Find(ctx context.Context, actor changelog.Actor, id string) (changelog.Entry, error)
	Done(ctx context.Context, entry changelog.Entry) error
}

func registerChangeRoutes(mux *routes, dependencies Dependencies) {
	mux.HandleFunc("GET /api/v1/changes", showList(dependencies, []string{"before"},
		func(request *http.Request, userID string, values url.Values) (any, error) {
			return dependencies.ChangeLog.Page(request.Context(), actorOf(request, userID), values.Get("before"))
		}))
	mux.HandleFunc("POST /api/v1/changes/{changeID}/undo", func(writer http.ResponseWriter, request *http.Request) {
		session, ok := readAboutPhotos(writer, request, dependencies, &struct{}{})
		if !ok {
			return
		}
		actor := actorOf(request, session.User.ID)
		change, err := dependencies.ChangeLog.Find(request.Context(), actor, request.PathValue("changeID"))
		if err != nil {
			writeListError(writer, request, dependencies, err)
			return
		}
		if change.About == changelog.Setting {
			takeSettingBack(writer, request, dependencies, session, change)
			return
		}
		doInFull(writer, request, dependencies, session, func(ctx context.Context, who photochanges.Actor, report func(photochanges.Progress)) (photochanges.Result, error) {
			nothing := photochanges.Result{Refused: []photochanges.Refusal{}}
			switch change.About {
			case changelog.Album:
				return nothing, dependencies.Albums.TakeBack(ctx, actor, change)
			case changelog.Person:
				return nothing, dependencies.People.Undo(ctx, actor, change.ID)
			case changelog.Tag:
				return nothing, dependencies.Tags.TakeBack(ctx, tags.Actor(who), change)
			}
			return dependencies.PhotoChanges.TakeBack(ctx, who, change, report)
		})
	})
}
