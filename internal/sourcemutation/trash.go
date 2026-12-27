package sourcemutation

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	trashDefaultLimit  = 60
	trashMaximumLimit  = 200
	trashMaximumScope  = 128
	trashMaximumCursor = 4096
	trashCursorVersion = "trash-v2"
)

type trashScopeLibrary struct {
	id                 string
	membershipRevision int64
	generation         int64
}

type trashCursor struct {
	Version string `json:"v"`
	Scope   string `json:"s"`
	Trashed string `json:"t"`
	AssetID string `json:"a"`
}

// trashItemsQuery is deliberately shared with the scale acceptance EXPLAIN.
// Keeping the SQL in one place makes the qualified plan describe the shipped
// authorization predicate, including its retention projection joins.
const trashItemsQuery = `
	WITH scoped(library_id) AS (SELECT unnest($1::uuid[])),
	candidates AS MATERIALIZED (
	  SELECT candidate.*
	  FROM scoped scope
	  CROSS JOIN LATERAL (
	SELECT a.asset_id::text,a.current_revision_id::text,a.library_id::text,l.name,
	       r.source_filename,r.width,r.height,a.trashed_at,a.state,a.lifecycle_generation,
	       CASE WHEN EXISTS(SELECT 1 FROM carlina.source_assets retention_source JOIN carlina.source_bindings retention_binding ON retention_binding.source_binding_id=retention_source.source_binding_id AND retention_binding.library_id=retention_source.library_id WHERE retention_source.asset_id=a.asset_id AND retention_source.library_id=a.library_id AND retention_binding.kind='nextcloud_dav') THEN 'external_retention'
	            WHEN hold.held THEN 'held'
	            WHEN a.state='trashed' AND retention_policy.eligibility_enabled AND a.trashed_at<=clock_timestamp()-interval '30 days' THEN 'retention_eligible'
	            ELSE 'restorable' END AS retention_state
	FROM carlina.assets a
	JOIN carlina.libraries l ON l.library_id=a.library_id
	JOIN carlina.asset_revisions r ON r.revision_id=a.current_revision_id AND r.asset_id=a.asset_id AND r.library_id=a.library_id
	JOIN carlina.blobs b ON b.blob_id=r.blob_id AND b.library_id=r.library_id
	JOIN carlina.asset_retention_hold_states hold ON hold.asset_id=a.asset_id AND hold.library_id=a.library_id
	JOIN carlina.retention_library_policy_states retention_policy ON retention_policy.library_id=a.library_id
	WHERE a.library_id=scope.library_id
	  AND a.state IN ('trash_pending','trashed','restore_pending')
	  AND r.state='ready' AND b.state='available'
	  AND (
		(a.source_attachment_generation=0 AND b.purpose='original' AND NOT EXISTS(SELECT 1 FROM carlina.source_assets msa WHERE msa.asset_id=a.asset_id AND msa.library_id=a.library_id))
		OR EXISTS(
			SELECT 1
			FROM carlina.source_assets sa
			JOIN carlina.source_objects so ON so.source_object_id=sa.source_object_id AND so.source_binding_id=sa.source_binding_id AND so.library_id=sa.library_id
			JOIN carlina.source_bindings sb ON sb.source_binding_id=sa.source_binding_id AND sb.library_id=sa.library_id AND sb.kind='nextcloud_dav'
			JOIN carlina.source_grants sg ON sg.source_grant_id=sa.source_grant_id AND sg.connector_account_id=sa.connector_account_id AND sg.library_id=sa.library_id
			JOIN carlina.connector_accounts ca ON ca.connector_account_id=sa.connector_account_id
			JOIN carlina.users owner_user ON owner_user.user_id=ca.user_id
			JOIN carlina.library_memberships owner_membership ON owner_membership.library_id=sa.library_id AND owner_membership.user_id=ca.user_id
			JOIN carlina.connector_credentials credential ON credential.connector_account_id=ca.connector_account_id AND credential.secret_kind='app_password' AND credential.state='active'
			JOIN carlina.source_selection_policies policy ON policy.policy_id=sb.active_policy_id AND policy.source_binding_id=sb.source_binding_id
			JOIN carlina.source_selection_decisions decision ON decision.source_object_id=so.source_object_id AND decision.policy_id=policy.policy_id AND decision.source_binding_id=sb.source_binding_id
			JOIN carlina.source_mutation_intents intent ON intent.mutation_id=a.lifecycle_mutation_id AND intent.target_kind='nextcloud_dav'
			WHERE sa.asset_id=a.asset_id AND sa.library_id=a.library_id
			  AND so.mutation_id=intent.mutation_id AND so.mutation_generation=a.lifecycle_generation AND NOT so.is_collection
			  AND ((a.state='trash_pending' AND so.state='active' AND so.mutation_state='trash_pending' AND intent.execution_generation=a.lifecycle_generation)
			    OR (a.state='restore_pending' AND so.state='active' AND so.mutation_state='restore_pending' AND intent.execution_generation=a.lifecycle_generation)
			    OR (a.state='trashed' AND so.state='active' AND so.mutation_state='trashed' AND intent.operation='trash' AND intent.execution_generation+1=a.lifecycle_generation))
			  AND sb.state='active' AND sb.runtime_available
			  AND sg.state='active' AND sg.grant_revision=sb.authority_revision
			  AND ca.state='active' AND owner_user.state='active'
			  AND owner_membership.state='active' AND owner_membership.role IN ('owner','manager','contributor')
			  AND decision.action='include'
		)
	  )
	  AND ($2::timestamptz IS NULL OR (a.trashed_at,a.asset_id) < ($2::timestamptz,$3::uuid))
	ORDER BY a.trashed_at DESC,a.asset_id DESC
	LIMIT $4
	  ) candidate
	)
	SELECT * FROM candidates
	ORDER BY trashed_at DESC,asset_id DESC
	LIMIT $4`

// Trash returns a safe metadata-only view of current lifecycle heads.  It
// intentionally does not delegate to catalog/media code: neither originals
// nor derivatives are authorized or hydrated for this endpoint.
func (r *Repository) Trash(ctx context.Context, actor Actor, in TrashOptions) (TrashPage, error) {
	if !validActor(actor, false) {
		return TrashPage{}, ErrInvalidInput
	}
	limit, requested, err := normalizeTrashOptions(in)
	if err != nil {
		return TrashPage{}, ErrInvalidInput
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return TrashPage{}, fmt.Errorf("begin trash list: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	scope, err := readTrashScope(ctx, tx, actor, requested)
	if err != nil {
		return TrashPage{}, classify(err)
	}
	scopeDigest := trashScopeDigest(actor, scope)
	cursor, err := decodeTrashCursor(in.Cursor, scopeDigest)
	if err != nil {
		return TrashPage{}, ErrInvalidInput
	}
	items, err := readTrashItems(ctx, tx, scope, cursor, limit+1)
	if err != nil {
		return TrashPage{}, err
	}
	page := TrashPage{Items: make([]TrashItem, 0, min(limit, len(items)))}
	if len(items) > limit {
		page.Items = append(page.Items, items[:limit]...)
		last := page.Items[len(page.Items)-1]
		page.NextCursor, err = encodeTrashCursor(scopeDigest, last.TrashedAt, last.AssetID)
		if err != nil {
			return TrashPage{}, err
		}
	} else {
		page.Items = append(page.Items, items...)
	}
	if err = tx.Commit(ctx); err != nil {
		return TrashPage{}, fmt.Errorf("commit trash list: %w", err)
	}
	return page, nil
}

func normalizeTrashOptions(in TrashOptions) (int, []string, error) {
	limit := in.Limit
	if limit == 0 {
		limit = trashDefaultLimit
	}
	if limit < 1 || limit > trashMaximumLimit || len(in.LibraryIDs) > trashMaximumScope {
		return 0, nil, ErrInvalidInput
	}
	ids := append([]string(nil), in.LibraryIDs...)
	for n := range ids {
		ids[n] = strings.ToLower(strings.TrimSpace(ids[n]))
		if !uuid.MatchString(ids[n]) {
			return 0, nil, ErrInvalidInput
		}
	}
	sort.Strings(ids)
	for n := 1; n < len(ids); n++ {
		if ids[n] == ids[n-1] {
			return 0, nil, ErrInvalidInput
		}
	}
	return limit, ids, nil
}

func readTrashScope(ctx context.Context, tx pgx.Tx, actor Actor, requested []string) ([]trashScopeLibrary, error) {
	rows, err := tx.Query(ctx, `
		SELECT m.library_id::text,m.membership_revision,p.generation
		FROM carlina.sessions s
		JOIN carlina.users u ON u.user_id=s.user_id
		JOIN carlina.library_memberships m ON m.user_id=u.user_id AND m.state='active'
		JOIN carlina.trash_library_projection_states p ON p.library_id=m.library_id
		WHERE s.session_id=$1::uuid AND s.user_id=$2::uuid AND s.csrf_hash=$3
		  AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision
		  AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp()
		  AND u.state='active'
		  AND (COALESCE(cardinality($4::uuid[]),0)=0 OR m.library_id=ANY($4::uuid[]))
		ORDER BY m.library_id`, actor.SessionID, actor.UserID, actor.CSRFHash, requested)
	if err != nil {
		return nil, fmt.Errorf("read trash scope: %w", err)
	}
	defer rows.Close()
	scope := make([]trashScopeLibrary, 0, len(requested))
	for rows.Next() {
		var entry trashScopeLibrary
		if err = rows.Scan(&entry.id, &entry.membershipRevision, &entry.generation); err != nil {
			return nil, err
		}
		scope = append(scope, entry)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(requested) > 0 && len(scope) != len(requested) {
		return nil, ErrAccessDenied
	}
	// A valid empty all-libraries scope is an empty page.  An explicit scope is
	// never silently narrowed, which avoids disguising a foreign ID as empty.
	return scope, nil
}

func trashScopeDigest(actor Actor, scope []trashScopeLibrary) string {
	h := sha256.New()
	_, _ = h.Write([]byte(actor.UserID))
	_, _ = h.Write([]byte{'|'})
	_, _ = h.Write([]byte(actor.SessionID))
	_, _ = h.Write([]byte{'|'})
	csrf := sha256.Sum256([]byte(actor.CSRFHash))
	_, _ = h.Write(csrf[:])
	for _, entry := range scope {
		_, _ = h.Write([]byte("|" + entry.id + ":" + fmt.Sprint(entry.membershipRevision) + ":" + fmt.Sprint(entry.generation)))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func readTrashItems(ctx context.Context, tx pgx.Tx, scope []trashScopeLibrary, cursor *trashCursor, limit int) ([]TrashItem, error) {
	if len(scope) == 0 {
		return []TrashItem{}, nil
	}
	ids := make([]string, len(scope))
	for n := range scope {
		ids[n] = scope[n].id
	}
	var beforeAt *time.Time
	var beforeID *string
	if cursor != nil {
		parsed, err := time.Parse(time.RFC3339Nano, cursor.Trashed)
		if err != nil {
			return nil, ErrInvalidInput
		}
		beforeAt, beforeID = &parsed, &cursor.AssetID
	}
	// The source-backed EXISTS clause is purposefully the narrow lifecycle
	// exception used by Status: it matches the asset's exact lifecycle head to
	// the source-object mutation head, and rechecks binding/grant/owner/
	// credential/current-policy authority.  It exposes none of those facts.
	// Each authorized library supplies at most one page worth of *already
	// visible* rows through the per-library partial index.  The final merge sort
	// is therefore bounded by scope×page size (at most 25,728 rows), rather than
	// sorting every tenant Trash row.  Keeping authority inside the lateral
	// branch is essential: filtering after the branch could underfill a page.
	rows, err := tx.Query(ctx, trashItemsQuery, ids, beforeAt, beforeID, limit)
	if err != nil {
		return nil, fmt.Errorf("read trash items: %w", err)
	}
	defer rows.Close()
	items := make([]TrashItem, 0, limit)
	for rows.Next() {
		var item TrashItem
		var state, retentionState string
		if err = rows.Scan(&item.AssetID, &item.CurrentRevisionID, &item.LibraryID, &item.LibraryName, &item.Filename, &item.Width, &item.Height, &item.TrashedAt, &state, &item.Generation, &retentionState); err != nil {
			return nil, err
		}
		item.LifecycleState = LifecycleState(state)
		item.RetentionState = RetentionState(retentionState)
		items = append(items, item)
	}
	return items, rows.Err()
}

func encodeTrashCursor(scope string, at time.Time, assetID string) (string, error) {
	if !uuid.MatchString(assetID) || at.IsZero() {
		return "", ErrInvalidInput
	}
	raw, err := json.Marshal(trashCursor{Version: trashCursorVersion, Scope: scope, Trashed: at.UTC().Format(time.RFC3339Nano), AssetID: assetID})
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func decodeTrashCursor(raw, scope string) (*trashCursor, error) {
	if raw == "" {
		return nil, nil
	}
	if len(raw) > trashMaximumCursor {
		return nil, ErrInvalidInput
	}
	bytes, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || len(bytes) == 0 || len(bytes) > trashMaximumCursor {
		return nil, ErrInvalidInput
	}
	decoder := json.NewDecoder(strings.NewReader(string(bytes)))
	decoder.DisallowUnknownFields()
	var cursor trashCursor
	if err = decoder.Decode(&cursor); err != nil {
		return nil, ErrInvalidInput
	}
	if err = decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, ErrInvalidInput
	}
	if cursor.Version != trashCursorVersion || cursor.Scope != scope || !uuid.MatchString(cursor.AssetID) {
		return nil, ErrInvalidInput
	}
	at, err := time.Parse(time.RFC3339Nano, cursor.Trashed)
	if err != nil || at.IsZero() || at.UTC().Format(time.RFC3339Nano) != cursor.Trashed {
		return nil, ErrInvalidInput
	}
	return &cursor, nil
}
