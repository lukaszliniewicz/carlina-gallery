package catalog

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// SearchResultPageScope is a trusted, transaction-bound bridge from the
// search package. It contains only opaque identities/digests; neither catalog
// nor the browser receives query, score, vector, model, or source data.
type SearchResultPageScope struct {
	ResultID       string
	UserID         string
	SessionID      string
	SelectorDigest string
}

const (
	searchResultCursorVersion = 1
	maximumSearchResultPage   = 200
	maximumSearchResultCursor = 1024
)

type searchResultCursor struct {
	Version int    `json:"v"`
	Digest  string `json:"d"`
	Ordinal int    `json:"o"`
}

// SearchResultPageInTransaction is the relevance-ordered counterpart to
// Timeline. Its opaque cursor binds only the trusted result selector digest
// and private ordinal; it never serializes asset IDs, score, vector, model, or
// provider information. The transaction is owned by the API coordinator,
// which resolves the actor/session-bound scope first.
func (catalog *BrowserCatalog) SearchResultPageInTransaction(ctx context.Context, tx pgx.Tx, scope SearchResultPageScope, cursor string, limit int) (TimelinePage, error) {
	if tx == nil || scope.ResultID == "" || scope.UserID == "" || scope.SelectorDigest == "" {
		return TimelinePage{}, ErrAccessDenied
	}
	if limit == 0 {
		limit = 60
	}
	if limit < 1 || limit > maximumSearchResultPage {
		return TimelinePage{}, ErrInvalidTimelineQuery
	}
	digest := searchResultCursorDigest(scope)
	decoded, err := decodeSearchResultCursor(cursor, digest)
	if err != nil {
		return TimelinePage{}, err
	}
	after := 0
	if decoded != nil {
		after = decoded.Ordinal
	}
	rows, err := tx.Query(ctx, `
		SELECT item.ordinal, item.asset_id::text, item.revision_id::text, item.library_id::text
		FROM carlina.search_result_scope_items AS item
		JOIN carlina.search_result_scopes AS scope ON scope.result_id=item.result_id
		JOIN carlina.search_result_scope_bindings AS binding ON binding.result_id=item.result_id
		 AND binding.library_id=item.library_id AND binding.run_id=item.run_id AND binding.space_id=item.space_id
		JOIN carlina.sessions AS session ON session.session_id=scope.session_id AND session.user_id=scope.user_id
		JOIN carlina.users AS gallery_user ON gallery_user.user_id=scope.user_id
		JOIN carlina.library_memberships AS membership ON membership.library_id=item.library_id AND membership.user_id=scope.user_id AND membership.state='active'
		WHERE item.result_id=$1::uuid AND scope.user_id=$2::uuid AND scope.session_id=$3::uuid
		  AND scope.selector_digest=$4 AND scope.expires_at>clock_timestamp()
		  AND session.revoked_at IS NULL AND session.idle_expires_at>clock_timestamp() AND session.absolute_expires_at>clock_timestamp()
		  AND session.auth_revision=gallery_user.auth_revision AND gallery_user.state='active'
		  AND item.ordinal>$5
		ORDER BY item.ordinal LIMIT $6`, scope.ResultID, scope.UserID, scope.SessionID, scope.SelectorDigest, after, maximumSearchResultPage)
	if err != nil {
		return TimelinePage{}, fmt.Errorf("query search result page frontier: %w", err)
	}
	defer rows.Close()
	type orderedSource struct {
		ordinal int
		source  AlbumItemSource
	}
	// A scope contains at most 200 immutable candidates. Read the complete
	// remaining ordinal frontier so authorization loss at an early rank cannot
	// produce an empty page whose later visible results are stranded behind a
	// continuation the browser never offers.
	frontier := make([]orderedSource, 0, maximumSearchResultPage)
	for rows.Next() {
		var item orderedSource
		if err := rows.Scan(&item.ordinal, &item.source.AssetID, &item.source.RevisionID, &item.source.LibraryID); err != nil {
			return TimelinePage{}, fmt.Errorf("scan search result page frontier: %w", err)
		}
		frontier = append(frontier, item)
	}
	if err := rows.Err(); err != nil {
		return TimelinePage{}, fmt.Errorf("iterate search result page frontier: %w", err)
	}
	sources := make([]AlbumItemSource, 0, len(frontier))
	for _, item := range frontier {
		sources = append(sources, item.source)
	}
	items, err := LoadCurrentTimelineItems(ctx, tx, scope.UserID, sources)
	if err != nil {
		return TimelinePage{}, err
	}
	visible := make([]struct {
		ordinal int
		item    TimelineItem
	}, 0, min(len(items), limit+1))
	itemIndex := 0
	for _, candidate := range frontier {
		if itemIndex >= len(items) {
			break
		}
		item := items[itemIndex]
		if item.AssetID != candidate.source.AssetID || item.RevisionID != candidate.source.RevisionID || item.LibraryID != candidate.source.LibraryID {
			continue
		}
		visible = append(visible, struct {
			ordinal int
			item    TimelineItem
		}{ordinal: candidate.ordinal, item: item})
		itemIndex++
		if len(visible) > limit {
			break
		}
	}
	page := TimelinePage{Items: make([]TimelineItem, 0, min(len(visible), limit))}
	for index := 0; index < len(visible) && index < limit; index++ {
		page.Items = append(page.Items, visible[index].item)
	}
	if len(visible) > limit {
		page.NextCursor = encodeSearchResultCursor(searchResultCursor{Version: searchResultCursorVersion, Digest: digest, Ordinal: visible[limit-1].ordinal})
	}
	return page, nil
}

func searchResultCursorDigest(scope SearchResultPageScope) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{"search-result-cursor-v1", scope.ResultID, scope.SelectorDigest}, "\x00")))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}
func encodeSearchResultCursor(cursor searchResultCursor) string {
	encoded, _ := json.Marshal(cursor)
	return base64.RawURLEncoding.EncodeToString(encoded)
}
func decodeSearchResultCursor(value, digest string) (*searchResultCursor, error) {
	if value == "" {
		return nil, nil
	}
	if strings.TrimSpace(value) != value || len(value) > maximumSearchResultCursor {
		return nil, ErrInvalidTimelineQuery
	}
	decoded, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || len(decoded) == 0 || !utf8.Valid(decoded) {
		return nil, ErrInvalidTimelineQuery
	}
	decoder := json.NewDecoder(bytes.NewReader(decoded))
	decoder.DisallowUnknownFields()
	var cursor searchResultCursor
	if err := decoder.Decode(&cursor); err != nil {
		return nil, ErrInvalidTimelineQuery
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) ||
		cursor.Version != searchResultCursorVersion || cursor.Ordinal < 1 || cursor.Ordinal > 200 ||
		len(cursor.Digest) != len(digest) || subtle.ConstantTimeCompare([]byte(cursor.Digest), []byte(digest)) != 1 {
		return nil, ErrInvalidTimelineQuery
	}
	return &cursor, nil
}
