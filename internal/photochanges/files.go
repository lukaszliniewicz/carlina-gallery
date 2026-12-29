package photochanges

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/albums"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

// filing gives photos another folder or another name. Their files move on the disk, so
// this is not one transaction like the other changes, see source.MovePhotos.
type filing struct {
	into struct {
		To     string `json:"to"`
		Number bool   `json:"number"`
	}
	called struct {
		Name string `json:"name"`
	}
	// back is where the photos were before a change that is undone.
	back *source.PhotoPlace

	folder source.ReceivingFolder
	// fixed is why the only photo cannot get another name.
	fixed string
	// chosen are all the photos, and settled those that have had their turn together
	// with another one.
	chosen, settled map[string]bool
}

func (filing *filing) rules() rules { return rules{photos: 50} }

func (*filing) apply(context.Context, *batch) error {
	return errors.New("files do not move in one transaction")
}

func (filing *filing) check() error {
	if filing.into.To != "" && !isID(filing.into.To) {
		return photolist.InputError("the folder has no valid ID")
	}
	if filing.into.To == "" && !source.IsName(filing.called.Name) {
		return photolist.InputError("this cannot be a name")
	}
	return nil
}

// parseStep reads a step from the log, which can also say where a photo was.
func parseStep(text []byte) (Change, error) {
	var step struct {
		BackTo *source.PhotoPlace `json:"back_to"`
	}
	if json.Unmarshal(text, &step) == nil && step.BackTo != nil {
		return Change{name: "back_to", kind: &filing{back: step.BackTo}}, nil
	}
	return Parse(text)
}

func (filing *filing) prepare(ctx context.Context, service *Service, actor Actor, ids []string) (err error) {
	filing.chosen, filing.settled = setOf(ids), map[string]bool{}
	session := sessionOf(actor)
	switch {
	case filing.back != nil:
		filing.folder, err = service.Files.ReceivingFolderAgain(ctx, session, *filing.back)
	case filing.into.To != "":
		filing.folder, err = service.Files.ReceivingFolder(ctx, session, filing.into.To)
	case len(ids) != 1:
		return photolist.InputError("only one photo at a time can get a name")
	default:
		seen, err := service.lists.Libraries(ctx, actor.UserID, ids)
		if err != nil {
			return err
		}
		filing.folder, err = service.Files.FolderOf(ctx, session, ids[0])
		switch {
		case !errors.Is(err, source.ErrNotFound) && !errors.Is(err, source.ErrForbidden):
			return err
		case len(seen) == 0:
			filing.fixed = Gone
		case errors.Is(err, source.ErrForbidden):
			filing.fixed = NotAllowed
		default:
			filing.fixed = ReadOnly
		}
		return nil
	}
	switch {
	case errors.Is(err, source.ErrNotFound):
		return photolist.ErrNotFound
	case errors.Is(err, source.ErrForbidden):
		return albums.ErrNotAllowed
	}
	return err
}

func sessionOf(actor Actor) identity.Session {
	return identity.Session{ID: actor.SessionID, User: identity.User{ID: actor.UserID}, CSRFHash: actor.CSRFHash}
}

// move does for some of the photos what applyOnce does for other changes.
func (filing *filing) move(ctx context.Context, service *Service, entry entry, ids []string) (outcome, error) {
	var done outcome
	var photos []string
	for _, id := range ids {
		switch {
		case filing.fixed != "":
			done.refuse(id, filing.fixed)
		case !filing.settled[id]:
			photos = append(photos, id)
		}
	}
	if len(photos) == 0 {
		return done, nil
	}
	wish := source.PhotosToMove{Session: sessionOf(entry.actor), RequestID: entry.actor.RequestID, To: filing.folder, Name: filing.called.Name,
		Number: filing.into.Number, Photos: photos, Chosen: filing.chosen, LeftAs: entry.leftAs,
		May: func(ctx context.Context, tx pgx.Tx, photos []string) (map[string]string, error) {
			return filing.refuses(ctx, tx, entry, photos)
		}}
	if filing.back != nil {
		wish.Name = filing.back.Name
	} else {
		wish.Entry = &changelog.Entry{ID: entry.logged, About: changelog.Photos, Change: entry.asked}
	}
	moved, err := service.Files.MovePhotos(ctx, wish)
	if err != nil {
		return outcome{}, err
	}
	for id, reason := range moved.Refused {
		if reason == source.PhotoBusy {
			done.again = append(done.again, id)
			continue
		}
		done.refuse(id, reason)
		filing.settled[id] = true
	}
	for _, id := range moved.Moved {
		done.done(id)
		filing.settled[id] = true
	}
	for _, id := range moved.Unchanged {
		filing.settled[id] = true
	}
	done.unchanged, done.along = len(moved.Unchanged), moved.Along
	return done, nil
}

// refuses holds photos and says why the person may not move the files of some.
func (filing *filing) refuses(ctx context.Context, tx pgx.Tx, entry entry, ids []string) (map[string]string, error) {
	batch := batch{Tx: tx, entry: entry}
	if err := batch.lock(ctx, rules{who: contributors, trash: true}, ids); err != nil {
		return nil, err
	}
	reasons := map[string]string{}
	for _, id := range ids {
		if reasons[id] = source.PhotoGone; !filing.chosen[id] {
			reasons[id] = NotAllowed // something else that belongs to a chosen photo
		}
	}
	for _, photo := range batch.photos {
		switch {
		case photo.State == "active":
			reasons[photo.ID] = photo.Fixed
		case photo.State == "restore_pending" || !filing.chosen[photo.ID]:
			reasons[photo.ID] = Busy
		}
	}
	return reasons, nil
}
