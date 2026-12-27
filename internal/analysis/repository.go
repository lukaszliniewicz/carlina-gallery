package analysis

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

// Repository owns passive disclosure and publication facts. Jobs remain the
// sole lease/attempt authority; no model or remote I/O runs in a transaction.
type Repository struct{ pool *pgxpool.Pool }

func NewRepository(pool *pgxpool.Pool) (*Repository, error) {
	if pool == nil {
		return nil, ErrInvalidInput
	}
	return &Repository{pool: pool}, nil
}
func safeDB(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if errors.Is(err, jobs.ErrLeaseLost) || errors.Is(err, jobs.ErrCancellationRequested) {
		return ErrLeaseLost
	}
	if errors.Is(err, access.ErrSourceAuthorityLost) {
		return ErrAccessDenied
	}
	var p *pgconn.PgError
	if errors.As(err, &p) && (p.Code == "23505" || p.Code == "40001" || p.Code == "40P01" || p.Code == "23514" || p.Code == "55000") {
		return ErrConflict
	}
	return errors.New("analysis database operation failed")
}
func begin(ctx context.Context, r *Repository) (pgx.Tx, error) {
	tx, e := r.pool.Begin(ctx)
	if e != nil {
		return nil, safeDB(e)
	}
	return tx, nil
}
func end(tx pgx.Tx) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = tx.Rollback(ctx)
}
func commit(ctx context.Context, tx pgx.Tx) error { return safeDB(tx.Commit(ctx)) }
func jsonBytes(v any) []byte                      { b, _ := json.Marshal(v); return b }
func uuid(ctx context.Context, tx pgx.Tx) (string, error) {
	var id string
	e := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&id)
	return id, safeDB(e)
}
func require(ctx context.Context, tx pgx.Tx, query string, args ...any) error {
	var yes bool
	e := tx.QueryRow(ctx, query, args...).Scan(&yes)
	if errors.Is(e, pgx.ErrNoRows) || e == nil && !yes {
		return ErrAccessDenied
	}
	return safeDB(e)
}

type approvedSource struct {
	ID                   string `json:"id"`
	PolicyID             string `json:"policy_id"`
	Selection            int64  `json:"selection"`
	Authority            int64  `json:"authority"`
	Kind                 string `json:"kind"`
	GrantID              string `json:"grant_id"`
	GrantRevision        int64  `json:"grant_revision"`
	ConnectorID          string `json:"connector_id"`
	ProcessingGeneration int64  `json:"processing_generation"`
	ProcessingPolicyID   string `json:"processing_policy_id,omitempty"`
}
type grant struct {
	AccessContext
	UserID       string
	AuthRevision int64
	AllowManaged bool
	Sources      []approvedSource
}

func (g grant) context() AccessContext {
	v := g.AccessContext
	v.SchemaVersion = SchemaVersion
	v.MaxRunItems = MaxRunItems
	v.MaxBatchItems = MaxBatchItems
	v.MaxInFlight = MaxInFlight
	v.MaxBatchBytes = MaxBatchBytes
	v.MaxBatchPixels = MaxBatchPixels
	return v
}
func lockPrincipal(ctx context.Context, tx pgx.Tx, user, library string) (int64, error) {
	var revision int64
	// Installation, library and executable-policy heads precede identities and domain mutexes.
	if _, e := tx.Exec(ctx, `SELECT 1 FROM carlina.installation WHERE singleton FOR SHARE`); e != nil {
		return 0, safeDB(e)
	}
	if e := require(ctx, tx, `SELECT TRUE FROM carlina.libraries WHERE library_id=$1::uuid FOR SHARE`, library); e != nil {
		return 0, e
	}
	if _, e := tx.Exec(ctx, `SELECT 1 FROM carlina.library_derivative_policy_states s JOIN carlina.library_derivative_policy_bindings b ON b.binding_id=s.current_binding_id AND b.library_id=s.library_id WHERE s.library_id=$1::uuid FOR SHARE OF s,b`, library); e != nil {
		return 0, safeDB(e)
	}
	// Taxonomy writers retain their head before updating membership. Acquire
	// its shared witness first to avoid the opposite membership→taxonomy order.
	if _, e := tx.Exec(ctx, `SELECT 1 FROM carlina.taxonomy_states WHERE library_id=$1::uuid FOR SHARE`, library); e != nil {
		return 0, safeDB(e)
	}
	e := tx.QueryRow(ctx, `SELECT u.auth_revision FROM carlina.users u JOIN carlina.library_memberships m ON m.user_id=u.user_id WHERE u.user_id=$1::uuid AND m.library_id=$2::uuid AND u.state='active' AND m.state='active' AND m.role IN ('owner','manager') FOR SHARE OF u,m`, user, library).Scan(&revision)
	if errors.Is(e, pgx.ErrNoRows) {
		return 0, ErrAccessDenied
	}
	if e != nil {
		return 0, safeDB(e)
	}
	return revision, nil
}
func readSource(ctx context.Context, tx pgx.Tx, user, library, id string) (approvedSource, error) {
	var s approvedSource
	e := tx.QueryRow(ctx, `SELECT source_binding_id::text,active_policy_id::text,selection_generation,authority_revision,kind,COALESCE(nextcloud_source_grant_id::text,'') FROM carlina.source_bindings WHERE source_binding_id=$1::uuid AND library_id=$2::uuid AND state='active' FOR SHARE`, id, library).Scan(&s.ID, &s.PolicyID, &s.Selection, &s.Authority, &s.Kind, &s.GrantID)
	if errors.Is(e, pgx.ErrNoRows) {
		return s, ErrAccessDenied
	}
	if e != nil {
		return s, safeDB(e)
	}
	switch s.Kind {
	case "local_readonly":
		e = require(ctx, tx, `SELECT TRUE FROM carlina.library_memberships m JOIN carlina.source_bindings b ON b.library_id=m.library_id WHERE b.source_binding_id=$1::uuid AND m.user_id=$2::uuid AND m.state='active' AND m.role='owner' AND b.runtime_available FOR SHARE OF m`, id, user)
	case "nextcloud_dav":
		e = tx.QueryRow(ctx, `SELECT g.grant_revision,c.connector_account_id::text FROM carlina.source_grants g JOIN carlina.connector_accounts c ON c.connector_account_id=g.connector_account_id WHERE g.source_grant_id=$1::uuid AND g.library_id=$2::uuid AND g.state='active' AND c.state='active' AND c.user_id=$3::uuid FOR SHARE OF g,c`, s.GrantID, library, user).Scan(&s.GrantRevision, &s.ConnectorID)
	default:
		e = ErrAccessDenied
	}
	if errors.Is(e, pgx.ErrNoRows) {
		return s, ErrAccessDenied
	}
	if e != nil {
		if errors.Is(e, ErrAccessDenied) {
			return s, e
		}
		return s, safeDB(e)
	}
	processing, e := source.ReadProcessingSelectionTx(ctx, tx, id, source.ProcessingVisualAnalysis)
	if errors.Is(e, source.ErrConflict) {
		return s, ErrAccessDenied
	}
	if e != nil {
		return s, safeDB(e)
	}
	s.ProcessingGeneration = processing.Generation
	s.ProcessingPolicyID = processing.PolicyID
	return s, nil
}
func authorize(ctx context.Context, tx pgx.Tx, actor Actor) (grant, error) {
	var g grant
	var encoded []byte
	if actor.direct != nil {
		if err := lockDirectProvider(ctx, tx, actor); err != nil {
			return g, err
		}
	}
	if !ValidDigest(actor.TokenHash) {
		return g, ErrAccessDenied
	}
	e := tx.QueryRow(ctx, `SELECT access_id::text,library_id::text,user_id::text,auth_revision,destination,recipe,expires_at,allow_managed,approved_sources FROM carlina.analysis_access_grants WHERE token_hash=$1`, actor.TokenHash).Scan(&g.AccessID, &g.LibraryID, &g.UserID, &g.AuthRevision, &g.Destination, &g.Recipe, &g.ExpiresAt, &g.AllowManaged, &encoded)
	if errors.Is(e, pgx.ErrNoRows) {
		return g, ErrAccessDenied
	}
	if e != nil {
		return g, safeDB(e)
	}
	revision, e := lockPrincipal(ctx, tx, g.UserID, g.LibraryID)
	if e != nil {
		return g, e
	}
	if revision != g.AuthRevision {
		return g, ErrAccessDenied
	}
	if json.Unmarshal(encoded, &g.Sources) != nil {
		return g, ErrAccessDenied
	}
	for _, want := range g.Sources {
		current, e := readSource(ctx, tx, g.UserID, g.LibraryID, want.ID)
		if e != nil {
			return g, e
		}
		if current != want {
			return g, ErrAccessDenied
		}
	}
	e = require(ctx, tx, `SELECT TRUE FROM carlina.analysis_access_grants g WHERE g.access_id=$1::uuid AND g.expires_at>clock_timestamp() AND NOT EXISTS(SELECT 1 FROM carlina.analysis_access_revocations v WHERE v.access_id=g.access_id) FOR UPDATE OF g`, g.AccessID)
	return g, e
}
func (r *Repository) Context(ctx context.Context, actor Actor) (AccessContext, error) {
	tx, e := begin(ctx, r)
	if e != nil {
		return AccessContext{}, e
	}
	defer end(tx)
	g, e := authorize(ctx, tx, actor)
	if e != nil {
		return AccessContext{}, e
	}
	if e = commit(ctx, tx); e != nil {
		return AccessContext{}, e
	}
	return g.context(), nil
}
func (r *Repository) IssueAccess(ctx context.Context, user string, spec AccessSpec) (IssuedAccess, error) {
	spec, e := NormalizeAccess(spec)
	if e != nil || !ValidUUID(user) {
		return IssuedAccess{}, ErrInvalidInput
	}
	token, hash, e := NewToken()
	if e != nil {
		return IssuedAccess{}, e
	}
	tx, e := begin(ctx, r)
	if e != nil {
		return IssuedAccess{}, e
	}
	defer end(tx)
	issued, e := issueAccessTx(ctx, tx, user, spec, token, hash)
	if e != nil {
		return IssuedAccess{}, e
	}
	if e = commit(ctx, tx); e != nil {
		return IssuedAccess{}, e
	}
	return issued, nil
}
func issueAccessTx(ctx context.Context, tx pgx.Tx, user string, spec AccessSpec, token, hash string) (IssuedAccess, error) {
	revision, e := lockPrincipal(ctx, tx, user, spec.LibraryID)
	if e != nil {
		return IssuedAccess{}, e
	}
	sources := make([]approvedSource, 0, len(spec.SourceBindingIDs))
	for _, id := range spec.SourceBindingIDs {
		s, e := readSource(ctx, tx, user, spec.LibraryID, id)
		if e != nil {
			return IssuedAccess{}, e
		}
		sources = append(sources, s)
	}
	g := grant{UserID: user, AuthRevision: revision, AllowManaged: spec.AllowManaged, Sources: sources}
	g.LibraryID = spec.LibraryID
	g.Destination = spec.Destination
	g.Recipe = spec.Recipe
	e = tx.QueryRow(ctx, `INSERT INTO carlina.analysis_access_grants(library_id,user_id,auth_revision,token_hash,destination,recipe,allow_managed,approved_sources,approved_external,expires_at) VALUES($1::uuid,$2::uuid,$3,$4,$5,$6,$7,$8::jsonb,TRUE,statement_timestamp()+$9*interval '1 second') RETURNING access_id::text,expires_at`, g.LibraryID, user, revision, hash, g.Destination, g.Recipe, g.AllowManaged, jsonBytes(sources), spec.ExpiresInSeconds).Scan(&g.AccessID, &g.ExpiresAt)
	if e != nil {
		return IssuedAccess{}, safeDB(e)
	}
	return IssuedAccess{Context: g.context(), Token: token}, nil
}
func (r *Repository) RevokeAccess(ctx context.Context, user, id string) (AccessContext, error) {
	if !ValidUUID(user) || !ValidUUID(id) {
		return AccessContext{}, ErrInvalidInput
	}
	tx, e := begin(ctx, r)
	if e != nil {
		return AccessContext{}, e
	}
	defer end(tx)
	var g grant
	e = tx.QueryRow(ctx, `SELECT access_id::text,library_id::text,destination,recipe,expires_at FROM carlina.analysis_access_grants WHERE access_id=$1::uuid`, id).Scan(&g.AccessID, &g.LibraryID, &g.Destination, &g.Recipe, &g.ExpiresAt)
	if e != nil {
		return AccessContext{}, safeDB(e)
	}
	if _, e = lockPrincipal(ctx, tx, user, g.LibraryID); e != nil {
		return AccessContext{}, e
	}
	if e = require(ctx, tx, `SELECT TRUE FROM carlina.analysis_access_grants WHERE access_id=$1::uuid FOR UPDATE`, id); e != nil {
		return AccessContext{}, e
	}
	if _, e = tx.Exec(ctx, `INSERT INTO carlina.analysis_access_revocations(access_id,library_id,user_id) VALUES($1::uuid,$2::uuid,$3::uuid) ON CONFLICT(access_id) DO NOTHING`, id, g.LibraryID, user); e != nil {
		return AccessContext{}, safeDB(e)
	}
	rows, e := tx.Query(ctx, `SELECT run_id::text FROM carlina.analysis_runs WHERE access_id=$1::uuid ORDER BY run_id`, id)
	if e != nil {
		return AccessContext{}, safeDB(e)
	}
	ids := []string{}
	for rows.Next() {
		var v string
		if e = rows.Scan(&v); e != nil {
			rows.Close()
			return AccessContext{}, safeDB(e)
		}
		ids = append(ids, v)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return AccessContext{}, safeDB(e)
	}
	for _, runID := range ids {
		if e = r.cancelWithJobs(ctx, tx, runID); e != nil {
			return AccessContext{}, e
		}
	}
	if e = commit(ctx, tx); e != nil {
		return AccessContext{}, e
	}
	return g.context(), nil
}

// lockAsset takes source binding before asset and all current mutable source
// witnesses. Revision locks are acquired after a job lock by the lease path.
func lockAsset(ctx context.Context, tx pgx.Tx, g grant, assetID string) error {
	eligible, err := lockAssetForListing(ctx, tx, g, assetID)
	if err != nil {
		return err
	}
	if !eligible {
		return ErrAccessDenied
	}
	return nil
}

// lockAssetForListing retains all ordinary source, asset and attachment locks,
// while reporting a purpose-scope exclusion as a filterable result for the
// bounded asset listing. Other authority failures remain errors.
func lockAssetForListing(ctx context.Context, tx pgx.Tx, g grant, assetID string) (bool, error) {
	// Attached bindings were SHARE-locked during grant authorization. Never
	// upgrade them: independent grants may concurrently read the same source.
	var binding, kind string
	e := tx.QueryRow(ctx, `SELECT sa.source_binding_id::text,b.kind FROM carlina.source_assets sa JOIN carlina.source_bindings b ON b.source_binding_id=sa.source_binding_id AND b.library_id=sa.library_id WHERE sa.asset_id=$1::uuid AND sa.library_id=$2::uuid`, assetID, g.LibraryID).Scan(&binding, &kind)
	if errors.Is(e, pgx.ErrNoRows) {
		if !g.AllowManaged {
			return false, ErrAccessDenied
		}
		kind, e = access.LockDerivativeSourceBinding(ctx, tx, assetID, g.LibraryID)
		if e != nil {
			return false, safeDB(e)
		}
		if kind != "" {
			return false, ErrAccessDenied
		}
		if e = require(ctx, tx, `SELECT TRUE FROM carlina.assets a WHERE a.asset_id=$1::uuid AND a.library_id=$2::uuid AND a.source_attachment_generation=0 AND NOT EXISTS(SELECT 1 FROM carlina.source_assets sa WHERE sa.asset_id=a.asset_id AND sa.library_id=a.library_id) FOR UPDATE OF a`, assetID, g.LibraryID); e != nil {
			return false, e
		}
	} else if e != nil {
		return false, safeDB(e)
	} else {
		var approved *approvedSource
		for _, source := range g.Sources {
			if source.ID == binding && source.Kind == kind {
				approved = &source
				break
			}
		}
		if approved == nil {
			return false, ErrAccessDenied
		}
	}
	if e = access.LockCurrentAssetSourceAuthority(ctx, tx, assetID, g.LibraryID, kind); e != nil {
		return false, safeDB(e)
	}
	if e = require(ctx, tx, `SELECT TRUE FROM carlina.assets WHERE asset_id=$1::uuid AND library_id=$2::uuid AND state='active' FOR UPDATE`, assetID, g.LibraryID); e != nil {
		return false, e
	}
	if e = access.RequireCurrentAssetSourceAuthority(ctx, tx, assetID, g.LibraryID); e != nil {
		return false, safeDB(e)
	}
	// The attachment may have changed while waiting for the asset lock.
	if kind != "" {
		if e = require(ctx, tx, `SELECT TRUE FROM carlina.source_assets WHERE asset_id=$1::uuid AND library_id=$2::uuid AND source_binding_id=$3::uuid FOR SHARE`, assetID, g.LibraryID, binding); e != nil {
			return false, e
		}
		var approved *approvedSource
		for index := range g.Sources {
			if g.Sources[index].ID == binding && g.Sources[index].Kind == kind {
				approved = &g.Sources[index]
				break
			}
		}
		if approved == nil {
			return false, ErrAccessDenied
		}
		eligible, err := source.ProcessingAssetEligibleTx(ctx, tx, assetID, g.LibraryID, source.ProcessingSelectionSnapshot{
			SourceBindingID: approved.ID,
			Purpose:         source.ProcessingVisualAnalysis,
			Generation:      approved.ProcessingGeneration,
			PolicyID:        approved.ProcessingPolicyID,
		})
		if errors.Is(err, source.ErrConflict) {
			return false, nil
		}
		if err != nil {
			return false, safeDB(err)
		}
		return eligible, nil
	}
	return true, nil
}
