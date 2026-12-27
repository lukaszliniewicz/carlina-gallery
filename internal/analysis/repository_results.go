package analysis

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

type pageCursor struct {
	Access      string `json:"a"`
	Run         string `json:"r"`
	Query       string `json:"q"`
	Publication int64  `json:"p"`
	After       int    `json:"o"`
	Human       string `json:"h"`
	Kind        string `json:"k"`
}

func encodeCursor(actor Actor, c pageCursor) string {
	data := jsonBytes(c)
	mac := hmac.New(sha256.New, []byte(actor.TokenHash))
	_, _ = mac.Write(data)
	return base64.RawURLEncoding.EncodeToString(data) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
func decodeCursor(actor Actor, raw string) (pageCursor, error) {
	var c pageCursor
	if len(raw) > 2048 {
		return c, ErrInvalidInput
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 2 {
		return c, ErrInvalidInput
	}
	data, e := base64.RawURLEncoding.DecodeString(parts[0])
	if e != nil {
		return c, ErrInvalidInput
	}
	signature, e := base64.RawURLEncoding.DecodeString(parts[1])
	if e != nil {
		return c, ErrInvalidInput
	}
	mac := hmac.New(sha256.New, []byte(actor.TokenHash))
	_, _ = mac.Write(data)
	if !hmac.Equal(mac.Sum(nil), signature) || json.Unmarshal(data, &c) != nil || c.After < 0 || c.After > MaxRunItems || c.Publication < 0 {
		return c, ErrInvalidInput
	}
	return c, nil
}

type effectiveItem struct {
	Ordinal int         `json:"ordinal"`
	Result  AssetResult `json:"-"`
	Text    string      `json:"text"`
}

func effectiveItems(ctx context.Context, tx pgx.Tx, g grant, run runRecord, highwater int64) ([]effectiveItem, string, error) {
	items, e := readFrozenItems(ctx, tx, run.ID)
	if e != nil {
		return nil, "", e
	}
	return effectiveAuthorizedItems(ctx, tx, g, run, highwater, items)
}

func effectiveAuthorizedItems(ctx context.Context, tx pgx.Tx, g grant, run runRecord, highwater int64, items []frozenItem) ([]effectiveItem, string, error) {
	effective := []effectiveItem{}
	signatures := make([]any, 0, len(items))
	for _, i := range items {
		review, e := readReview(ctx, tx, ReviewTarget{AssetID: i.AssetID, RevisionID: i.RevisionID})
		if e != nil {
			return nil, "", e
		}
		tags, tagSignature, e := readUserTags(ctx, tx, g.LibraryID, ReviewTarget{AssetID: i.AssetID, RevisionID: i.RevisionID})
		if e != nil {
			return nil, "", e
		}
		signatures = append(signatures, struct {
			Item   string
			Review int64
			Tags   string
		}{i.ID, review.Generation, tagSignature})
		rows, e := tx.Query(ctx, `SELECT component,result FROM carlina.analysis_component_results WHERE item_id=$1::uuid AND run_id=$2::uuid AND publication_generation<=$3 ORDER BY component`, i.ID, run.ID, highwater)
		if e != nil {
			return nil, "", safeDB(e)
		}
		components := map[Component]ComponentResult{}
		for rows.Next() {
			var component Component
			var encoded []byte
			if e = rows.Scan(&component, &encoded); e != nil {
				rows.Close()
				return nil, "", safeDB(e)
			}
			var result ComponentResult
			if json.Unmarshal(encoded, &result) != nil {
				rows.Close()
				return nil, "", ErrConflict
			}
			components[component] = result
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return nil, "", safeDB(e)
		}
		if len(components) == 0 {
			continue
		}
		components = ApplyReview(run.Manifest, components, review, tags)
		result := AssetResult{ItemID: i.ID, AssetID: i.AssetID, RevisionID: i.RevisionID, Components: components, UserTags: tags, ReviewGeneration: review.Generation}
		effective = append(effective, effectiveItem{Ordinal: i.Ordinal, Result: result, Text: BuildSearchText(run.Manifest, components, tags)})
	}
	sort.Slice(effective, func(a, b int) bool { return effective[a].Ordinal < effective[b].Ordinal })
	signature, e := CanonicalDigest(signatures)
	return effective, signature, e
}
func preparePage(ctx context.Context, r *Repository, tx pgx.Tx, actor Actor, id, raw, query, kind string) (runRecord, []effectiveItem, pageCursor, error) {
	var c pageCursor
	g, e := authorize(ctx, tx, actor)
	if e != nil {
		return runRecord{}, nil, c, e
	}
	run, e := loadRun(ctx, tx, g, id)
	if e != nil {
		return run, nil, c, e
	}
	if e = requireRunFacts(ctx, tx, run); e != nil {
		return run, nil, c, e
	}
	if e = lockAllItems(ctx, tx, g, run); e != nil {
		return run, nil, c, e
	}
	digest, e := CanonicalDigest(query)
	if e != nil {
		return run, nil, c, e
	}
	c = pageCursor{Access: g.AccessID, Run: run.ID, Query: digest, Publication: run.Publication, Kind: kind}
	if raw != "" {
		c, e = decodeCursor(actor, raw)
		if e != nil {
			return run, nil, c, e
		}
		if c.Access != g.AccessID || c.Run != run.ID || c.Query != digest || c.Kind != kind || c.Publication > run.Publication {
			return run, nil, c, ErrConflict
		}
	}
	items, signature, e := effectiveItems(ctx, tx, g, run, c.Publication)
	if e != nil {
		return run, nil, c, e
	}
	if raw != "" && c.Human != signature {
		return run, nil, c, ErrConflict
	}
	c.Human = signature
	return run, items, c, nil
}
func (r *Repository) Results(ctx context.Context, actor Actor, input ResultsInput) (ResultPage, error) {
	if input.Limit == 0 {
		input.Limit = 20
	}
	if input.Limit < 1 || input.Limit > 20 || !ValidUUID(input.RunID) {
		return ResultPage{}, ErrInvalidInput
	}
	tx, e := begin(ctx, r)
	if e != nil {
		return ResultPage{}, e
	}
	defer end(tx)
	_, items, c, e := preparePage(ctx, r, tx, actor, input.RunID, input.Cursor, "", "results")
	if e != nil {
		return ResultPage{}, e
	}
	page := ResultPage{Items: []AssetResult{}}
	for _, item := range items {
		if item.Ordinal <= c.After {
			continue
		}
		if len(page.Items) == input.Limit {
			page.NextCursor = encodeCursor(actor, c)
			break
		}
		page.Items = append(page.Items, item.Result)
		c.After = item.Ordinal
	}
	if e = commit(ctx, tx); e != nil {
		return ResultPage{}, e
	}
	return page, nil
}
func (r *Repository) Search(ctx context.Context, actor Actor, input SearchInput) (SearchPage, error) {
	input.Query = strings.TrimSpace(input.Query)
	if input.Limit == 0 {
		input.Limit = 20
	}
	if input.Limit < 1 || input.Limit > 20 || !ValidUUID(input.RunID) || input.Query == "" || !utf8.ValidString(input.Query) || len(input.Query) > 1024 || utf8.RuneCountInString(input.Query) > 256 || strings.ContainsRune(input.Query, 0) {
		return SearchPage{}, ErrInvalidInput
	}
	tx, e := begin(ctx, r)
	if e != nil {
		return SearchPage{}, e
	}
	defer end(tx)
	_, items, c, e := preparePage(ctx, r, tx, actor, input.RunID, input.Cursor, input.Query, "search")
	if e != nil {
		return SearchPage{}, e
	}
	// One bounded recordset is evaluated by PostgreSQL's real multilingual
	// literal-token FTS. Effective text is computed after current human masks.
	rows, e := tx.Query(ctx, `WITH docs AS (SELECT ordinal,text FROM jsonb_to_recordset($1::jsonb) AS doc(ordinal integer,text text)),q AS (SELECT plainto_tsquery('simple',$2) query) SELECT docs.ordinal,ts_headline('simple',docs.text,q.query,'StartSel=, StopSel=, MaxWords=35, MinWords=10, MaxFragments=1') FROM docs CROSS JOIN q WHERE docs.ordinal>$3 AND to_tsvector('simple',docs.text)@@q.query ORDER BY docs.ordinal LIMIT $4`, jsonBytes(items), input.Query, c.After, input.Limit+1)
	if e != nil {
		return SearchPage{}, safeDB(e)
	}
	byOrdinal := map[int]AssetResult{}
	for _, i := range items {
		byOrdinal[i.Ordinal] = i.Result
	}
	page := SearchPage{Hits: []SearchHit{}}
	for rows.Next() {
		var ordinal int
		var snippet string
		if e = rows.Scan(&ordinal, &snippet); e != nil {
			rows.Close()
			return SearchPage{}, safeDB(e)
		}
		if len(page.Hits) == input.Limit {
			page.NextCursor = encodeCursor(actor, c)
			continue
		}
		v := byOrdinal[ordinal]
		page.Hits = append(page.Hits, SearchHit{ItemID: v.ItemID, AssetID: v.AssetID, RevisionID: v.RevisionID, Snippet: snippet})
		c.After = ordinal
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return SearchPage{}, safeDB(e)
	}
	if e = commit(ctx, tx); e != nil {
		return SearchPage{}, e
	}
	return page, nil
}
