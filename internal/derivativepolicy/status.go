package derivativepolicy

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	// ErrAccessDenied deliberately covers unknown, foreign, former, and
	// insufficient memberships alike so the status route cannot become a
	// library-existence oracle.
	ErrAccessDenied   = errors.New("derivative policy access is not permitted")
	ErrInvalidInput   = errors.New("derivative policy input is invalid")
	ErrUnavailable    = errors.New("derivative policy is unavailable")
	ErrConflict       = errors.New("derivative policy activation conflicts")
	ErrReplayConflict = errors.New("derivative policy activation idempotency replay conflicts")
	statusUUID        = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	statusDigest      = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Actor carries only already-resolved browser session facts. The repository
// revalidates them in the same read transaction as membership and policy.
type Actor struct {
	UserID    string
	SessionID string
	CSRFHash  string
	RequestID string
}

type State string

const (
	StateLegacy            State = "legacy"
	StatePendingActivation State = "pending_activation"
	StateActive            State = "active"
)

// Status is the closed browser projection. A legacy v1 root intentionally has
// no selection or estimate fields; a supported typed root exposes only safe policy choices
// and the planner-derived automatic-output upper bound.
type Status struct {
	State                     State      `json:"state"`
	Generation                int64      `json:"generation,omitempty"`
	Selection                 *Selection `json:"selection,omitempty"`
	FutureAutomaticOutputsMax int        `json:"future_automatic_outputs_max,omitempty"`
	FutureStorageEstimate     string     `json:"future_storage_estimate,omitempty"`
	FutureDurationEstimate    string     `json:"future_duration_estimate,omitempty"`
}

type Service interface {
	Status(context.Context, Actor, string) (Status, error)
	Activate(context.Context, Actor, ActivationInput) (Status, error)
}

type Repository struct{ pool *pgxpool.Pool }

var _ Service = (*Repository)(nil)

func NewRepository(pool *pgxpool.Pool) (*Repository, error) {
	if pool == nil {
		return nil, fmt.Errorf("derivative policy repository requires a database")
	}
	return &Repository{pool: pool}, nil
}

func (repository *Repository) Status(ctx context.Context, actor Actor, libraryID string) (Status, error) {
	actor = normalizeStatusActor(actor)
	if !validStatusActor(actor) || !validStatusUUID(libraryID) {
		return Status{}, ErrInvalidInput
	}
	// This read takes row-share locks as an authority fence. PostgreSQL does
	// not permit SELECT ... FOR SHARE in a read-only transaction, so use the
	// default read-write transaction mode. READ COMMITTED is intentional: the
	// library lock is acquired first, and each following authority/policy query
	// must observe a membership mutation that was waiting on that lock rather
	// than aborting with a repeatable-read serialization failure. The
	// transaction is still read-only at the application level: it performs no
	// INSERT/UPDATE/DELETE.
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return Status{}, fmt.Errorf("begin derivative policy status: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck

	// Establish the library lock before membership authority. Membership
	// mutations use this same library-before-membership order; keeping it here
	// prevents a status read from deadlocking a concurrent role change or
	// revocation. Unknown libraries remain opaque.
	var authorizedLibraryID string
	err = transaction.QueryRow(ctx, `
		SELECT library.library_id::text
		FROM carlina.libraries AS library
		WHERE library.library_id = $1::uuid
		FOR SHARE OF library
	`, libraryID).Scan(&authorizedLibraryID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Status{}, ErrAccessDenied
	}
	if err != nil {
		return Status{}, fmt.Errorf("lock derivative policy status library: %w", err)
	}

	// Establish current session, user, and active owner/manager membership
	// authority after the library lock and before touching the policy.
	err = transaction.QueryRow(ctx, `
		SELECT membership.library_id::text
		FROM carlina.sessions AS session
		JOIN carlina.users AS gallery_user
		  ON gallery_user.user_id = session.user_id
		JOIN carlina.library_memberships AS membership
		  ON membership.user_id = session.user_id
		WHERE session.session_id = $1::uuid
		  AND session.user_id = $2::uuid
		  AND session.csrf_hash = $3
		  AND session.revoked_at IS NULL
		  AND session.auth_revision = gallery_user.auth_revision
		  AND session.idle_expires_at > clock_timestamp()
		  AND session.absolute_expires_at > clock_timestamp()
		  AND gallery_user.state = 'active'
		  AND membership.library_id = $4::uuid
		  AND membership.state = 'active'
		  AND membership.role IN ('owner', 'manager')
		FOR SHARE OF session, gallery_user, membership
	`, actor.SessionID, actor.UserID, actor.CSRFHash, libraryID).Scan(&authorizedLibraryID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Status{}, ErrAccessDenied
	}
	if err != nil {
		return Status{}, fmt.Errorf("validate derivative policy status authority: %w", err)
	}

	// Read and fence the exact library binding only after authority has been
	// established. A missing policy (including a NULL binding) is an internal
	// unavailable state, not an access result, because the first query already
	// proved the current member owns/manages this exact library.
	row := derivativeStatusRow{}
	err = transaction.QueryRow(ctx, `
	SELECT library.library_id::text, binding.generation, binding.origin,
		EXISTS (SELECT 1 FROM carlina.library_derivative_policy_executable_current executable
			WHERE executable.library_id=library.library_id AND executable.binding_id=binding.binding_id),
		policy.policy_id::text, policy.version, policy.definition_digest,
			CASE WHEN definition_v3.policy_id IS NOT NULL THEN 3 WHEN definition_v2.policy_id IS NOT NULL THEN 2 END,
			COALESCE(definition_v3.policy_id::text, definition_v2.policy_id::text),
			COALESCE(definition_v3.selection_mode, definition_v2.selection_mode),
			COALESCE(definition_v3.preferred_format, definition_v2.preferred_format),
			COALESCE(definition_v3.catalogue_format, definition_v2.catalogue_format),
			COALESCE(definition_v3.jpeg_compatibility, definition_v2.jpeg_compatibility),
			definition_v2.prewarm_browsing, definition_v2.prewarm_full_screen,
			COALESCE(definition_v3.fallback_formats, definition_v2.fallback_formats),
			COALESCE(definition_v3.quality, definition_v2.quality),
			COALESCE(definition_v3.canonical_definition, definition_v2.canonical_definition),
			COALESCE(definition_v3.definition_digest, definition_v2.definition_digest),
			((definition_v3.policy_id IS NOT NULL)::int + (definition_v2.policy_id IS NOT NULL)::int)
		FROM carlina.libraries AS library
		JOIN carlina.library_derivative_policy_current AS binding
		  ON binding.library_id = library.library_id
		JOIN carlina.derivative_policies AS policy
		  ON policy.policy_id = binding.policy_id
		 AND policy.definition_digest = binding.policy_definition_digest
		LEFT JOIN carlina.derivative_policy_v2_definitions AS definition_v2
		  ON definition_v2.policy_id = policy.policy_id
		LEFT JOIN carlina.derivative_policy_v3_definitions AS definition_v3
		  ON definition_v3.policy_id = policy.policy_id
		WHERE library.library_id = $1::uuid
		FOR SHARE OF library, policy
	`, authorizedLibraryID).Scan(
		&row.LibraryID, &row.Generation, &row.Origin, &row.RuntimeCurrent, &row.RootPolicyID, &row.PolicyVersion, &row.RootDigest,
		&row.SidecarVersion, &row.SidecarPolicyID, &row.SelectionMode, &row.PreferredFormat,
		&row.CatalogueFormat, &row.JPEGCompatibility, &row.PrewarmBrowsing,
		&row.PrewarmFullScreen, &row.FallbackFormats, &row.Quality,
		&row.CanonicalDefinition, &row.SidecarDigest, &row.SidecarCount,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Status{}, ErrUnavailable
	}
	if err != nil {
		return Status{}, fmt.Errorf("read derivative policy status: %w", err)
	}
	status, err := projectDerivativeStatus(row)
	if err != nil {
		return Status{}, err
	}
	return status, transaction.Commit(ctx)
}

type derivativeStatusRow struct {
	LibraryID           string
	Generation          int64
	Origin              string
	RuntimeCurrent      bool
	RootPolicyID        string
	PolicyVersion       int
	RootDigest          string
	SidecarVersion      sql.NullInt64
	SidecarPolicyID     sql.NullString
	SelectionMode       sql.NullString
	PreferredFormat     sql.NullString
	CatalogueFormat     sql.NullString
	JPEGCompatibility   sql.NullString
	PrewarmBrowsing     sql.NullBool
	PrewarmFullScreen   sql.NullBool
	FallbackFormats     sql.NullString
	Quality             sql.NullString
	CanonicalDefinition sql.NullString
	SidecarDigest       sql.NullString
	SidecarCount        int
}

func projectDerivativeStatus(row derivativeStatusRow) (Status, error) {
	if !statusDigest.MatchString(strings.TrimSpace(row.RootDigest)) {
		return Status{}, ErrUnavailable
	}
	if !row.SidecarVersion.Valid && !row.SidecarPolicyID.Valid {
		if row.PolicyVersion != 1 {
			return Status{}, ErrUnavailable
		}
		return Status{State: StateLegacy, Generation: row.Generation}, nil
	}
	if row.SidecarCount != 1 || !row.SidecarVersion.Valid || int(row.SidecarVersion.Int64) != row.PolicyVersion ||
		!row.SidecarPolicyID.Valid || !row.SelectionMode.Valid || !row.PreferredFormat.Valid ||
		!row.CatalogueFormat.Valid || !row.JPEGCompatibility.Valid || !row.FallbackFormats.Valid || !row.Quality.Valid ||
		!row.CanonicalDefinition.Valid || !row.SidecarDigest.Valid {
		return Status{}, ErrUnavailable
	}
	var definition Definition
	var err error
	switch row.PolicyVersion {
	case Version:
		if row.PrewarmBrowsing.Valid || row.PrewarmFullScreen.Valid {
			return Status{}, ErrUnavailable
		}
		definition, err = ValidateStoredV3(StoredV3Input{
			RootVersion: row.PolicyVersion, RootPolicyID: row.RootPolicyID, RootDefinitionDigest: strings.TrimSpace(row.RootDigest),
			SidecarPolicyID: row.SidecarPolicyID.String, SelectionMode: row.SelectionMode.String,
			PreferredFormat: row.PreferredFormat.String, CatalogueFormat: row.CatalogueFormat.String,
			JPEGCompatibility: row.JPEGCompatibility.String, FallbackFormats: row.FallbackFormats.String,
			Quality: row.Quality.String, CanonicalDefinition: row.CanonicalDefinition.String,
			SidecarDigest: strings.TrimSpace(row.SidecarDigest.String),
		})
	case V2Version:
		if !row.PrewarmBrowsing.Valid || !row.PrewarmFullScreen.Valid {
			return Status{}, ErrUnavailable
		}
		definition, err = ValidateStoredV2(StoredV2Input{
			RootVersion: row.PolicyVersion, RootPolicyID: row.RootPolicyID, RootDefinitionDigest: strings.TrimSpace(row.RootDigest),
			SidecarPolicyID: row.SidecarPolicyID.String, SelectionMode: row.SelectionMode.String,
			PreferredFormat: row.PreferredFormat.String, CatalogueFormat: row.CatalogueFormat.String,
			JPEGCompatibility: row.JPEGCompatibility.String, PrewarmBrowsing: row.PrewarmBrowsing.Bool,
			PrewarmFullScreen: row.PrewarmFullScreen.Bool, FallbackFormats: row.FallbackFormats.String,
			Quality: row.Quality.String, CanonicalDefinition: row.CanonicalDefinition.String,
			SidecarDigest: strings.TrimSpace(row.SidecarDigest.String),
		})
	default:
		return Status{}, ErrUnavailable
	}
	if err != nil {
		return Status{}, ErrUnavailable
	}
	maximum, err := AutomaticOutputUpperBound(definition.Policy)
	if err != nil {
		return Status{}, ErrUnavailable
	}
	selection := definitionSelection(definition)
	state := StatePendingActivation
	if row.Origin == string(BindingOriginActivation) && row.RuntimeCurrent {
		state = StateActive
	}
	return Status{
		State: state, Generation: row.Generation, Selection: &selection, FutureAutomaticOutputsMax: maximum,
		FutureStorageEstimate:  PreviewStorageEstimateMediaRequired,
		FutureDurationEstimate: PreviewDurationEstimateMeasurementsRequired,
	}, nil
}

func definitionSelection(definition Definition) Selection {
	selection := Selection{Mode: definition.Mode}
	if definition.Mode == SelectionAdvanced {
		selection.PreferredFormat = definition.Policy.PreferredBrowsingFormat
		selection.JPEGCompatibility = definition.Policy.JPEGCompatibility
		selection.FallbackFormats = append([]OutputFormat(nil), definition.Policy.OnDemandFallbacks...)
		if selection.FallbackFormats == nil {
			selection.FallbackFormats = []OutputFormat{}
		}
		selection.Quality = definition.Policy.Quality
	}
	return selection
}

func normalizeStatusActor(actor Actor) Actor {
	actor.UserID = strings.ToLower(strings.TrimSpace(actor.UserID))
	actor.SessionID = strings.ToLower(strings.TrimSpace(actor.SessionID))
	actor.CSRFHash = strings.ToLower(strings.TrimSpace(actor.CSRFHash))
	actor.RequestID = strings.TrimSpace(actor.RequestID)
	return actor
}

func validStatusActor(actor Actor) bool {
	return validStatusUUID(actor.UserID) && validStatusUUID(actor.SessionID) && statusDigest.MatchString(actor.CSRFHash)
}

func validStatusUUID(value string) bool {
	return value == strings.ToLower(value) && statusUUID.MatchString(value)
}
