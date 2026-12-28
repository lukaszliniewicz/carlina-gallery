package queue

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/descriptions"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photochanges"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
)

// Decision is what becomes of a name that models have proposed as a tag.
type Decision struct {
	Name string
	// Tag is the ID of a tag, or nothing for the one with this name, which is made if it
	// does not exist.
	Tag string
	// Ignore says that the name is no tag.
	Ignore bool
	// KnownOnly leaves out libraries in which there would have to be a new tag.
	KnownOnly bool
}

// Decide applies a decision to the photos that have the name already, and to all later
// results.
func (service *Service) Decide(ctx context.Context, actor Actor, decision Decision) error {
	name, tag := decision.Name, decision.Tag
	photos, err := service.lists.ProposedIn(ctx, actor.UserID, name)
	if err != nil {
		return err
	}
	if len(photos) == 0 {
		return photolist.ErrNotFound
	}
	// tags has the tag for each library, or nothing where the name is no tag.
	tags := map[string]string{}
	what, made := "changed", false
	if decision.Ignore {
		what = "ignored"
		roles, err := service.lists.Libraries(ctx, actor.UserID, photos)
		if err != nil {
			return err
		}
		for library, role := range roles {
			if role != "viewer" {
				tags[library] = ""
			}
		}
	} else {
		if tag == "" {
			tag = name
		}
		if tags, made, err = service.changes.Tag(ctx, actor, photos, tag, decision.KnownOnly); err != nil {
			return err
		}
		if len(tags) == 0 {
			return photolist.InputError("there is no such tag yet, and you may not make new ones")
		}
	}
	libraries, ids := []string{}, []string{}
	for library, tag := range tags {
		libraries, ids = append(libraries, library), append(ids, tag)
	}
	// First for later results, so that none slips through in between.
	if err := service.write(ctx, actor, func(transaction pgx.Tx) error {
		if !made { // the log knows about a new tag already
			if err := changelog.Note(ctx, transaction, actor.UserID, actor.SessionID, changelog.Tag, what, name); err != nil {
				return err
			}
		}
		_, err := transaction.Exec(ctx, `
			INSERT INTO carlina.tag_decisions (library_id, called, tag_id)
			SELECT library_id, lower(normalize($2, NFC)), NULLIF(given.tag, '')::uuid
			FROM unnest($3::uuid[], $4::text[]) AS given (library_id, tag) JOIN carlina.library_memberships AS membership USING (library_id)
			WHERE membership.user_id = $1::uuid AND membership.state = 'active' AND membership.role <> 'viewer'
			ON CONFLICT (library_id, called) DO UPDATE SET tag_id = excluded.tag_id`, actor.UserID, name, libraries, ids)
		return err
	}); err != nil {
		return err
	}
	return service.inParts(ctx, actor, photos, func(transaction pgx.Tx, photos []photolist.Seen) error {
		photos = slices.DeleteFunc(photos, func(photo photolist.Seen) bool {
			_, decided := tags[photo.Library]
			return !decided
		})
		return descriptions.Settle(ctx, transaction, name, tags, idsOf(photos))
	})
}

const photosAtOnce = 1000

// inParts changes photos, some in each transaction. It leaves out those that the
// person may not change any more.
func (service *Service) inParts(ctx context.Context, actor Actor, ids []string, change func(pgx.Tx, []photolist.Seen) error) error {
	for part := range slices.Chunk(ids, photosAtOnce) {
		if _, err := database.Retry(ctx, func() (struct{}, error) {
			return struct{}{}, pgx.BeginFunc(ctx, service.pool, func(transaction pgx.Tx) error {
				photos, err := photochanges.Lock(ctx, transaction, actor, false, part)
				if err != nil || len(photos) == 0 {
					return err
				}
				return change(transaction, photos)
			})
		}); err != nil {
			return fmt.Errorf("change what models have seen: %w", err)
		}
	}
	return nil
}

func idsOf(photos []photolist.Seen) []string {
	ids := make([]string, len(photos))
	for index, photo := range photos {
		ids[index] = photo.ID
	}
	return ids
}
