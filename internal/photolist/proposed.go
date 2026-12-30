package photolist

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// Proposed is a name that models have given to photos although it is no tag of
// their library.
type Proposed struct {
	Name    string  `json:"name"`
	Photos  int     `json:"photos"`
	Samples []Photo `json:"samples"`
}

// proposals returns what finds the proposed names of photos that the person may
// change.
func (search *search) proposals() string {
	return `
		FROM carlina.listed_photos AS photo
		JOIN carlina.assets AS asset ON asset.asset_id = photo.asset_id
		JOIN carlina.library_memberships AS membership ON membership.library_id = asset.library_id
			AND membership.user_id = ` + search.argument(search.userID) + `::uuid AND membership.role <> 'viewer'
		JOIN carlina.photo_descriptions AS seen ON seen.asset_id = photo.asset_id AND seen.revision_id = photo.revision_id
			AND seen.shown AND seen.proposed <> '{}'
		CROSS JOIN LATERAL unnest(seen.proposed) AS proposed (name)
		WHERE ` + search.where
}

const maximumProposed = 200

// Proposed returns the names that models have proposed as tags, the most frequent
// first, with three photos for each. A photo counts once, also if a result has the name
// in two spellings.
func (repository *Repository) Proposed(ctx context.Context, userID string) ([]Proposed, error) {
	names := []Proposed{}
	err := repository.read(ctx, func(transaction pgx.Tx) error {
		search, err := newSearch(ctx, transaction, repository.Model, userID, Selection{})
		if err != nil {
			return err
		}
		rows, _ := search.query(ctx, `
			SELECT mode() WITHIN GROUP (ORDER BY proposed.name), count(DISTINCT photo.asset_id), (array_agg(DISTINCT photo.asset_id::text))[1:3]`+
			search.proposals()+` GROUP BY lower(normalize(proposed.name, NFC)) ORDER BY 2 DESC, 1 LIMIT `+fmt.Sprint(maximumProposed))
		var samples []string
		names, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (name Proposed, err error) {
			var ids []string
			err = row.Scan(&name.Name, &name.Photos, &ids)
			samples = append(samples, ids...)
			for _, id := range ids {
				name.Samples = append(name.Samples, Photo{ID: id})
			}
			return name, err
		})
		if err != nil {
			return fmt.Errorf("read proposed tags: %w", err)
		}
		photos, err := Load(ctx, transaction, userID, samples)
		if err != nil {
			return err
		}
		loaded := map[string]Photo{}
		for _, photo := range photos {
			loaded[photo.ID] = photo
		}
		for index := range names {
			shown := []Photo{}
			for _, sample := range names[index].Samples {
				if photo, found := loaded[sample.ID]; found {
					shown = append(shown, photo)
				}
			}
			names[index].Samples = shown
		}
		return nil
	})
	return names, err
}

// ProposedIn returns the photos for which models have proposed a name.
func (repository *Repository) ProposedIn(ctx context.Context, userID, name string) (ids []string, err error) {
	err = repository.read(ctx, func(transaction pgx.Tx) error {
		search, err := newSearch(ctx, transaction, repository.Model, userID, Selection{})
		if err != nil {
			return err
		}
		sql := `SELECT DISTINCT photo.asset_id::text` + search.proposals()
		rows, _ := search.query(ctx, sql+` AND lower(normalize(proposed.name, NFC)) = lower(normalize(`+search.argument(name)+`, NFC)) ORDER BY 1`)
		if ids, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return fmt.Errorf("find photos with a proposed tag: %w", err)
		}
		return nil
	})
	return ids, err
}
