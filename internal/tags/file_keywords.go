package tags

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"golang.org/x/text/unicode/norm"
)

const maximumFileKeywords = 100

// FileKeywords lists the keywords from files that photos of a library have. The
// search looks at every part of a path. Without one, all keywords count.
func (repository *Repository) FileKeywords(ctx context.Context, actor Actor, libraryID, search string) (page FileKeywordPage, err error) {
	if libraryID, err = normalizeUUID(libraryID); err != nil {
		return FileKeywordPage{}, ErrInvalidInput
	}
	if actor, err = normalizeActor(actor, false); err != nil {
		return FileKeywordPage{}, ErrInvalidInput
	}
	pattern := "%" + strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(strings.ToLower(norm.NFC.String(strings.TrimSpace(search)))) + "%"
	page.Keywords = []FileKeyword{}
	err = pgx.BeginTxFunc(ctx, repository.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		if _, err := authorizeLibrary(ctx, tx, actor, libraryID, false, false); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT keyword.keyword_id::text, keyword.path[cardinality(keyword.path)], keyword.path
			FROM carlina.file_keywords AS keyword
			WHERE keyword.library_id = $1::uuid AND lower(array_to_string(keyword.path, ' ')) LIKE $2 ESCAPE '\'
			  AND EXISTS (
				SELECT FROM carlina.file_keywords AS narrower
				JOIN carlina.photo_tags AS given ON given.tag_id = narrower.keyword_id
				JOIN carlina.assets AS asset ON asset.asset_id = given.asset_id AND asset.state = 'active'
				WHERE (narrower.keyword_id = keyword.keyword_id OR narrower.ancestors @> ARRAY[keyword.keyword_id])
				  AND carlina.asset_source_permitted(given.asset_id))
			ORDER BY lower(array_to_string(keyword.path, ' ')), keyword.keyword_id
			LIMIT $3`, libraryID, pattern, maximumFileKeywords+1)
		if err != nil {
			return err
		}
		page.Keywords, err = pgx.AppendRows(page.Keywords, rows, pgx.RowToStructByPos[FileKeyword])
		return err
	})
	if err != nil {
		return FileKeywordPage{}, fmt.Errorf("read keywords of files: %w", err)
	}
	if page.More = len(page.Keywords) > maximumFileKeywords; page.More {
		page.Keywords = page.Keywords[:maximumFileKeywords]
	}
	return page, nil
}
