// Package consents decides which photos an AI service may have. A service in the house
// may have those that the folder rules leave to it. One outside also needs the consent
// of the people whose photos they are.
//
// There is one consent for a provider, for search by meaning and for descriptions. It
// is only about what the gallery itself sends. Programs that somebody connects see what
// this person sees.
package consents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

var (
	ErrInvalid = errors.New("the consent is not valid")
	// ErrForbidden means that somebody else decides about these photos.
	ErrForbidden = errors.New("this person cannot decide about these photos")
	ErrNotFound  = errors.New("no such provider outside the house is connected")
)

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// Part is the uploaded photos of a library, or those of one source. The numbers grow
// with every change of the source, its folders and its rules for one purpose. Two parts
// are therefore equal only if nothing has changed in between, not even back and forth.
type Part struct {
	LibraryID  string
	SourceID   string // empty for uploaded photos
	Authority  int64
	Selection  int64
	Processing int64
	PolicyID   string // the rules for the purpose, if the source has any
}

type Parts []Part

// Lists returns the libraries whose uploaded photos are among the parts, and the
// sources.
func (parts Parts) Lists() (uploads, sources []string) {
	uploads, sources = []string{}, []string{}
	for _, part := range parts {
		if part.SourceID == "" {
			uploads = append(uploads, part.LibraryID)
		} else {
			sources = append(sources, part.SourceID)
		}
	}
	return uploads, sources
}

// Querier is a pool or a transaction.
type Querier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

// liveSource is true for a source that is connected and still in the hands of
// somebody who belongs to the library.
const liveSource = `binding.state = 'active' AND binding.authority_revision > 0
	AND binding.selection_generation > 0 AND binding.active_policy_id IS NOT NULL
	AND (binding.kind = 'local_readonly' AND EXISTS (
			SELECT FROM carlina.users AS creator
			JOIN carlina.library_memberships AS member ON member.user_id = creator.user_id
			WHERE creator.user_id = binding.created_by AND creator.state = 'active' AND member.library_id = binding.library_id
			  AND member.state = 'active' AND member.role IN ('owner', 'manager', 'contributor'))
		OR binding.kind = 'nextcloud_dav' AND EXISTS (
			SELECT FROM carlina.source_grants AS source_grant
			JOIN carlina.connector_accounts AS connector ON connector.connector_account_id = source_grant.connector_account_id
			JOIN carlina.users AS owner ON owner.user_id = connector.user_id
			JOIN carlina.library_memberships AS member ON member.user_id = owner.user_id AND member.library_id = source_grant.library_id
			WHERE source_grant.source_grant_id = binding.nextcloud_source_grant_id AND source_grant.library_id = binding.library_id
			  AND source_grant.state = 'active' AND connector.state = 'active' AND owner.state = 'active' AND member.state = 'active'
			  AND EXISTS (
				SELECT FROM carlina.connector_credentials AS credential
				WHERE credential.connector_account_id = connector.connector_account_id
				  AND credential.secret_kind = 'app_password' AND credential.state = 'active')))`

// giver joins somebody who may send photos of a library out of the house: an owner or a
// manager who is a member, being an administrator is not enough.
const giver = `carlina.library_memberships AS giver
	JOIN carlina.users AS person ON person.user_id = giver.user_id AND person.state = 'active'
	  AND giver.state = 'active' AND giver.role IN ('owner', 'manager')`

// giverOfSource is true if the giver may also decide about a source: folders on the
// server belong to the owner of the library, a Nextcloud to the person whose account it
// is.
const giverOfSource = `(binding.kind = 'local_readonly' AND giver.role = 'owner'
	OR binding.kind = 'nextcloud_dav' AND EXISTS (
		SELECT FROM carlina.source_grants AS source_grant
		JOIN carlina.connector_accounts AS connector ON connector.connector_account_id = source_grant.connector_account_id
		WHERE source_grant.source_grant_id = binding.nextcloud_source_grant_id AND connector.user_id = giver.user_id))`

// Allowed returns what a provider may have of some libraries at this moment. This is
// the only place that decides it.
func Allowed(ctx context.Context, database Querier, providerID string, purpose source.ProcessingPurpose, libraries []string) (Parts, error) {
	rows, _ := database.Query(ctx, `
		WITH provider AS (
			SELECT provider_id, config_digest, requires_disclosure AS external
			FROM carlina.embedding_provider_profiles WHERE provider_id = $1::uuid
		), library AS (
			SELECT library_id, external FROM unnest($3::uuid[]) AS given (library_id) CROSS JOIN provider
		), consent AS (
			SELECT consent.*, CASE $2 WHEN 'embedding' THEN search_generation ELSE description_generation END AS processing_generation, giver.role, giver.user_id
			FROM carlina.consents AS consent
			JOIN provider ON provider.provider_id = consent.provider_id AND provider.config_digest = consent.provider_config_digest
			JOIN (`+giver+`) ON giver.library_id = consent.library_id AND giver.user_id = consent.given_by
		)
		SELECT library.library_id::text, '', 0::bigint, 0::bigint, 0::bigint, ''
		FROM library
		WHERE NOT external OR EXISTS (
			SELECT FROM consent WHERE consent.library_id = library.library_id AND consent.source_binding_id IS NULL)
		UNION ALL
		SELECT library.library_id::text, binding.source_binding_id::text, binding.authority_revision, binding.selection_generation,
			COALESCE(rules.generation, 0), COALESCE(rules.active_policy_id::text, '')
		FROM library
		JOIN carlina.source_bindings AS binding ON binding.library_id = library.library_id
		LEFT JOIN carlina.source_processing_bindings AS rules
		  ON rules.source_binding_id = binding.source_binding_id AND rules.purpose = $2
		WHERE `+liveSource+` AND (NOT external OR EXISTS (
			SELECT FROM consent AS giver
			WHERE giver.library_id = library.library_id AND giver.source_binding_id = binding.source_binding_id
			  AND giver.authority_revision = binding.authority_revision
			  AND giver.selection_generation = binding.selection_generation
			  AND giver.processing_generation = COALESCE(rules.generation, 0)
			  AND `+giverOfSource+`))`, providerID, string(purpose), libraries)
	parts, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Part])
	if err != nil {
		return nil, fmt.Errorf("read what an AI service may have: %w", err)
	}
	return parts, nil
}

// ForDescriptions returns what the gallery may send to a provider for descriptions at this
// moment, of all libraries. With a digest, the provider also has to have this address and
// key.
func ForDescriptions(ctx context.Context, database Querier, provider, digest string) (Parts, error) {
	rows, _ := database.Query(ctx, `
		SELECT provider_id::text, ARRAY(SELECT library_id::text FROM carlina.libraries) FROM carlina.embedding_provider_profiles
		WHERE provider_key = $1 AND state <> 'disabled' AND ($2::text = '' OR config_digest::text = $2::text)`, provider, digest)
	type known struct {
		ID        string
		Libraries []string
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[known])
	if err != nil {
		return nil, fmt.Errorf("find a provider that describes photos: %w", err)
	}
	if len(found) == 0 {
		return nil, nil
	}
	return Allowed(ctx, database, found[0].ID, source.ProcessingVisualAnalysis, found[0].Libraries)
}

// Given returns what some libraries have ever let a provider have, as far as it is still
// there. The numbers are missing, because it may not count any more.
func Given(ctx context.Context, database Querier, providerID string, libraries []string) (Parts, error) {
	rows, _ := database.Query(ctx, `
		SELECT consent.library_id::text, COALESCE(consent.source_binding_id::text, ''), 0::bigint, 0::bigint, 0::bigint, ''
		FROM carlina.consents AS consent
		WHERE consent.provider_id = $1::uuid AND consent.library_id = ANY($2::uuid[]) AND (consent.source_binding_id IS NULL OR EXISTS (
			SELECT FROM carlina.source_bindings AS binding
			WHERE binding.source_binding_id = consent.source_binding_id AND `+liveSource+`))`, providerID, libraries)
	parts, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Part])
	if err != nil {
		return nil, fmt.Errorf("read what libraries have allowed an AI service: %w", err)
	}
	return parts, nil
}

// Approval is the answer to whether a provider outside the house may have the uploaded
// photos of a library, or those of a source.
type Approval struct {
	SourceID string `json:"source_id"` // empty for uploaded photos
	Allowed  bool   `json:"allowed"`
	// Outdated means that it was allowed, but the provider, the source or its folders
	// have changed since.
	Outdated bool `json:"outdated"`
	// Yours says whether the person who asks can decide about it.
	Yours bool `json:"yours"`
}

// Approvals returns what a library has answered for some purposes, first about the
// uploaded photos.
func Approvals(ctx context.Context, database Querier, userID, libraryID, providerID string, purposes ...source.ProcessingPurpose) ([]Approval, error) {
	times := map[string]int{}
	for _, purpose := range purposes {
		allowed, err := Allowed(ctx, database, providerID, purpose, []string{libraryID})
		if err != nil {
			return nil, err
		}
		for _, part := range allowed {
			times[part.SourceID]++
		}
	}
	rows, _ := database.Query(ctx, `
		WITH giver AS (
			SELECT giver.user_id, giver.role FROM `+giver+` WHERE giver.library_id = $2::uuid AND giver.user_id = $3::uuid
		), given AS (
			SELECT source_binding_id FROM carlina.consents WHERE library_id = $2::uuid AND provider_id = $1::uuid
		)
		SELECT '' AS source_id, EXISTS (SELECT FROM given WHERE source_binding_id IS NULL), EXISTS (SELECT FROM giver), timestamptz '-infinity' AS added
		UNION ALL
		SELECT binding.source_binding_id::text, EXISTS (SELECT FROM given WHERE given.source_binding_id = binding.source_binding_id),
			EXISTS (SELECT FROM giver WHERE `+giverOfSource+`), binding.created_at
		FROM carlina.source_bindings AS binding
		WHERE binding.library_id = $2::uuid AND `+liveSource+`
		ORDER BY added, source_id`, providerID, libraryID, userID)
	approvals := []Approval{}
	var approval Approval
	if _, err := pgx.ForEachRow(rows, []any{&approval.SourceID, &approval.Outdated, &approval.Yours, nil}, func() error {
		approval.Allowed = times[approval.SourceID] == len(purposes)
		approval.Outdated = approval.Outdated && !approval.Allowed
		approvals = append(approvals, approval)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read what a library allows an AI service: %w", err)
	}
	return approvals, nil
}

// Actor is a signed-in person who decides about photos.
type Actor struct {
	UserID    string
	RequestID string
}

// maximumSources limits one consent.
const maximumSources = 256

// Give replaces what a person lets a provider outside the house have of a library: the
// uploaded photos and those of some sources. Sources that others decide about are left
// alone.
func Give(ctx context.Context, transaction pgx.Tx, actor Actor, libraryID, providerID string, uploaded bool, sourceIDs []string) error {
	if len(sourceIDs) > maximumSources || slices.ContainsFunc(sourceIDs, func(id string) bool { return !uuidPattern.MatchString(id) }) {
		return ErrInvalid
	}
	// Who stores a vector holds this row, and it stands for the consents as well. The
	// sources come after it, as everywhere.
	for _, lock := range []string{
		`SELECT FROM carlina.library_search WHERE library_id = $1::uuid FOR UPDATE`,
		`SELECT FROM carlina.source_bindings WHERE library_id = $1::uuid ORDER BY source_binding_id FOR SHARE`,
	} {
		if _, err := transaction.Exec(ctx, lock, libraryID); err != nil {
			return fmt.Errorf("lock the consents of a library: %w", err)
		}
	}
	current, err := Approvals(ctx, transaction, actor.UserID, libraryID, providerID)
	if err != nil {
		return err
	}
	mine := []string{}
	for _, one := range current {
		if one.Yours && one.SourceID != "" {
			mine = append(mine, one.SourceID)
		}
	}
	if !current[0].Yours || slices.ContainsFunc(sourceIDs, func(id string) bool { return !slices.Contains(mine, id) }) {
		return ErrForbidden
	}
	if _, err := transaction.Exec(ctx, `
		DELETE FROM carlina.consents AS consent
		WHERE library_id = $1::uuid AND provider_id = $2::uuid AND (source_binding_id IS NULL OR source_binding_id = ANY($3::uuid[])
			OR NOT EXISTS (SELECT FROM carlina.source_bindings AS binding
				WHERE binding.source_binding_id = consent.source_binding_id AND `+liveSource+`))`, libraryID, providerID, mine); err != nil {
		return fmt.Errorf("replace what a library allows an AI service: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.consents (library_id, provider_id, source_binding_id, provider_config_digest,
			authority_revision, selection_generation, search_generation, description_generation, given_by)
		SELECT $1::uuid, provider.provider_id, allowed.source_binding_id, provider.config_digest,
			allowed.authority_revision, allowed.selection_generation, allowed.search_generation, allowed.description_generation, $5::uuid
		FROM carlina.embedding_provider_profiles AS provider
		CROSS JOIN (
			SELECT NULL::uuid AS source_binding_id, 0::bigint AS authority_revision, 0::bigint AS selection_generation,
				0::bigint AS search_generation, 0::bigint AS description_generation
			WHERE $3::boolean
			UNION ALL
			SELECT binding.source_binding_id, binding.authority_revision, binding.selection_generation,
				COALESCE((SELECT generation FROM carlina.source_processing_bindings WHERE source_binding_id = binding.source_binding_id AND purpose = 'embedding'), 0),
				COALESCE((SELECT generation FROM carlina.source_processing_bindings WHERE source_binding_id = binding.source_binding_id AND purpose = 'visual_analysis'), 0)
			FROM carlina.source_bindings AS binding WHERE binding.source_binding_id = ANY($4::uuid[])
		) AS allowed
		WHERE provider.provider_id = $2::uuid`, libraryID, providerID, uploaded, sourceIDs, actor.UserID); err != nil {
		return fmt.Errorf("save what a library allows an AI service: %w", err)
	}
	details, err := json.Marshal(map[string]any{"uploaded": uploaded, "sources": len(sourceIDs)})
	if err != nil {
		return err
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.audit_events (actor_user_id, library_id, event_type, subject_type, subject_id, request_id, details)
		VALUES ($1::uuid, $2::uuid, 'library.provider_allowed', 'ai_provider', $3, NULLIF($4, ''), $5::jsonb)`,
		actor.UserID, libraryID, providerID, actor.RequestID, details); err != nil {
		return fmt.Errorf("record a consent: %w", err)
	}
	return nil
}

// Service lets people decide about providers that describe photos. For search, that
// happens with its other settings.
type Service struct{ pool *pgxpool.Pool }

func New(pool *pgxpool.Pool) *Service { return &Service{pool} }

// Provider is a provider outside the house, with what a library lets it have.
type Provider struct {
	Key       string     `json:"provider"`
	Name      string     `json:"name"`
	Approvals []Approval `json:"approvals"`
}

// Library returns what a library lets some providers have, for people who manage it.
func (service *Service) Library(ctx context.Context, userID, libraryID string, providers []string) ([]Provider, error) {
	known := []Provider{}
	err := pgx.BeginTxFunc(ctx, service.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(transaction pgx.Tx) error {
		if err := manages(ctx, transaction, userID, libraryID); err != nil {
			return err
		}
		rows, _ := transaction.Query(ctx, `
			SELECT provider_id::text, provider_key, display_name FROM carlina.embedding_provider_profiles
			WHERE provider_key = ANY($1::text[]) AND requires_disclosure AND state <> 'disabled' ORDER BY display_name, provider_key`, providers)
		var ids []string
		var id string
		var provider Provider
		if _, err := pgx.ForEachRow(rows, []any{&id, &provider.Key, &provider.Name}, func() error {
			ids, known = append(ids, id), append(known, provider)
			return nil
		}); err != nil {
			return fmt.Errorf("read the providers outside the house: %w", err)
		}
		for index := range known {
			var err error
			if known[index].Approvals, err = Approvals(ctx, transaction, userID, libraryID, ids[index],
				source.ProcessingEmbedding, source.ProcessingVisualAnalysis); err != nil {
				return err
			}
		}
		return nil
	})
	return known, err
}

func manages(ctx context.Context, transaction pgx.Tx, userID, libraryID string) error {
	if !uuidPattern.MatchString(libraryID) {
		return ErrInvalid
	}
	found, err := transaction.Exec(ctx, `
		SELECT FROM carlina.users AS person WHERE user_id = $1::uuid AND state = 'active' AND (system_role = 'admin' OR EXISTS (
			SELECT FROM carlina.library_memberships AS member
			WHERE member.user_id = person.user_id AND member.library_id = $2::uuid AND member.state = 'active' AND member.role IN ('owner', 'manager')))`,
		userID, libraryID)
	if err != nil {
		return fmt.Errorf("check who manages a library: %w", err)
	}
	if found.RowsAffected() == 0 {
		return ErrForbidden
	}
	return nil
}

// Give is Give for a provider by its key.
func (service *Service) Give(ctx context.Context, actor Actor, libraryID, provider string, uploaded bool, sourceIDs []string) error {
	return pgx.BeginFunc(ctx, service.pool, func(transaction pgx.Tx) error {
		if err := manages(ctx, transaction, actor.UserID, libraryID); err != nil {
			return err
		}
		var id string
		err := transaction.QueryRow(ctx, `
			SELECT provider_id::text FROM carlina.embedding_provider_profiles
			WHERE provider_key = $1 AND requires_disclosure AND state <> 'disabled'`, provider).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("find a provider outside the house: %w", err)
		}
		return Give(ctx, transaction, actor, libraryID, id, uploaded, sourceIDs)
	})
}

// MayDescribe returns those of some libraries of which a provider may describe photos,
// all of them or a part, for each provider.
func (service *Service) MayDescribe(ctx context.Context, providers, libraries []string) (map[string][]string, error) {
	rows, _ := service.pool.Query(ctx, `
		SELECT provider_key, provider_id::text FROM carlina.embedding_provider_profiles WHERE provider_key = ANY($1::text[]) AND state <> 'disabled'`, providers)
	ids := map[string]string{}
	var key, id string
	if _, err := pgx.ForEachRow(rows, []any{&key, &id}, func() error { ids[key] = id; return nil }); err != nil {
		return nil, fmt.Errorf("read the providers: %w", err)
	}
	allowed := map[string][]string{}
	for key, id := range ids {
		parts, err := Allowed(ctx, service.pool, id, source.ProcessingVisualAnalysis, libraries)
		if err != nil {
			return nil, err
		}
		for _, part := range parts {
			if !slices.Contains(allowed[key], part.LibraryID) {
				allowed[key] = append(allowed[key], part.LibraryID)
			}
		}
	}
	return allowed, nil
}
