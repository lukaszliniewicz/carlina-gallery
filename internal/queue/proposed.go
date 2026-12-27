package queue

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/descriptions"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photochanges"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
)

// Decide says what becomes of a name that models have proposed as a tag, for the
// photos that have it already and for all later results. tag is the ID of a tag, or
// nothing for the one with this name, which is made if it does not exist. With
// ignore, the name is no tag.
func (service *Service) Decide(ctx context.Context, actor Actor, name, tag string, ignore bool) error {
	photos, err := service.lists.ProposedIn(ctx, actor.UserID, name)
	if err != nil {
		return err
	}
	if len(photos) == 0 {
		return photolist.ErrNotFound
	}
	// tags has the tag for each library, or nothing where the name is no tag.
	tags := map[string]string{}
	if ignore {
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
		if tags, err = service.changes.Tag(ctx, actor, photos, tag); err != nil {
			return err
		}
		if len(tags) == 0 {
			return photolist.InputError("this account cannot make new tags")
		}
	}
	libraries, ids := []string{}, []string{}
	for library, tag := range tags {
		libraries, ids = append(libraries, library), append(ids, tag)
	}
	// First for later results, so that none slips through in between.
	if err := service.write(ctx, actor, func(transaction pgx.Tx) error {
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
