package identity

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
)

const (
	initialLibraryKey = "photos"
)

// CreateInitialLibrary atomically creates the fixed first Photos library and
// its active owner membership. Only an exact replay by the same current admin
// is accepted after creation; another library or a changed topology conflicts.
func (repository *Repository) CreateInitialLibrary(ctx context.Context, session Session,
	library NewLibrary, requestID string,
) (OnboardingLibraryResult, error) {
	library, err := library.checked()
	if err != nil {
		return OnboardingLibraryResult{}, err
	}
	if !repository.initialLibraryStoresConfigured() {
		return OnboardingLibraryResult{}, ErrOnboardingUnavailable
	}

	result, err := database.Retry(ctx, func() (OnboardingLibraryResult, error) {
		return repository.createInitialLibraryOnce(ctx, session, library, requestID)
	})
	if database.IsTransactionConflict(err) {
		return OnboardingLibraryResult{}, ErrOnboardingUnavailable
	}
	return result, err
}

func (repository *Repository) createInitialLibraryOnce(ctx context.Context, session Session,
	library NewLibrary, requestID string,
) (OnboardingLibraryResult, error) {
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return OnboardingLibraryResult{}, fmt.Errorf("begin initial-library creation: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck

	// The transaction-scoped lock makes concurrent browser attempts converge on
	// one first-library shape. A retried transaction turns the
	// one possible stale snapshot into the exact replay path.
	if _, err := transaction.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('carlina.identity.initial_library'))`); err != nil {
		return OnboardingLibraryResult{}, fmt.Errorf("lock initial-library creation: %w", err)
	}
	if err := repository.requireCurrentAdminSessionLocked(ctx, transaction, session); err != nil {
		return OnboardingLibraryResult{}, err
	}
	libraries, err := readInitialLibraryShapes(ctx, transaction)
	if err != nil {
		return OnboardingLibraryResult{}, err
	}
	if len(libraries) == 1 {
		membership, replayErr := repository.exactInitialLibraryReplay(ctx, transaction, session.User.ID, library, libraries[0])
		if replayErr != nil {
			return OnboardingLibraryResult{}, replayErr
		}
		if err := transaction.Commit(ctx); err != nil {
			return OnboardingLibraryResult{}, fmt.Errorf("commit initial-library replay: %w", err)
		}
		return OnboardingLibraryResult{Membership: membership, Created: false}, nil
	}
	if len(libraries) != 0 {
		return OnboardingLibraryResult{}, ErrConflict
	}
	originalStoreID, err := ensureInitialLocalStore(ctx, transaction, repository.managedOriginalStoreKey)
	if err != nil {
		return OnboardingLibraryResult{}, err
	}
	previewStoreID, err := ensureInitialLocalStore(ctx, transaction, repository.previewStoreKey)
	if err != nil {
		return OnboardingLibraryResult{}, err
	}

	var libraryID string
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.libraries (
			library_key, name, original_store_id, preview_store_id, language
		)
		VALUES ($1, $2, $3::uuid, $4::uuid, $5)
		RETURNING library_id::text`, initialLibraryKey, library.Name, originalStoreID, previewStoreID, library.Language).Scan(&libraryID); err != nil {
		return OnboardingLibraryResult{}, fmt.Errorf("create initial library: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.library_memberships
			(library_id, user_id, role, state, location_precision, membership_revision, created_by)
		VALUES ($1::uuid, $2::uuid, 'owner', 'active', 'exact', 1, $2::uuid)`, libraryID, session.User.ID); err != nil {
		return OnboardingLibraryResult{}, fmt.Errorf("create initial-library owner membership: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.audit_events
			(actor_user_id, actor_session_id, library_id, event_type, subject_type, subject_id, outcome, request_id)
		VALUES ($1::uuid, $2::uuid, $3::uuid, 'identity.initial_library_created', 'library', $3::uuid::text, 'success', NULLIF($4, ''))`,
		session.User.ID, session.ID, libraryID, requestID); err != nil {
		return OnboardingLibraryResult{}, fmt.Errorf("write initial-library audit event: %w", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return OnboardingLibraryResult{}, fmt.Errorf("commit initial-library creation: %w", err)
	}
	return OnboardingLibraryResult{Membership: Membership{
		LibraryID: libraryID, LibraryKey: initialLibraryKey, LibraryName: library.Name,
		Role: MembershipRoleOwner, LocationPrecision: LocationExact, Revision: 1,
	}, Created: true}, nil
}

type initialLibraryShape struct {
	libraryID          string
	libraryKey         string
	name               string
	language           string
	originalStoreKey   string
	originalStoreKind  string
	originalStoreState string
	previewStoreKey    string
	previewStoreKind   string
	previewStoreState  string
}

func readInitialLibraryShapes(ctx context.Context, transaction pgx.Tx) ([]initialLibraryShape, error) {
	rows, err := transaction.Query(ctx, `
	SELECT l.library_id::text, l.library_key, l.name, l.language,
			o.backend_key, o.kind, o.state,
			COALESCE(d.backend_key, ''), COALESCE(d.kind, ''), COALESCE(d.state, '')
		FROM carlina.libraries AS l
		JOIN carlina.stores AS o ON o.store_id = l.original_store_id
		LEFT JOIN carlina.stores AS d ON d.store_id = l.preview_store_id
		ORDER BY l.library_id
		FOR UPDATE OF l, o`)
	if err != nil {
		return nil, fmt.Errorf("inspect initial-library topology: %w", err)
	}
	defer rows.Close()
	shapes := make([]initialLibraryShape, 0, 1)
	for rows.Next() {
		var shape initialLibraryShape
		if err := rows.Scan(&shape.libraryID, &shape.libraryKey, &shape.name, &shape.language,
			&shape.originalStoreKey, &shape.originalStoreKind, &shape.originalStoreState,
			&shape.previewStoreKey, &shape.previewStoreKind, &shape.previewStoreState); err != nil {
			return nil, fmt.Errorf("scan initial-library topology: %w", err)
		}
		shapes = append(shapes, shape)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("inspect initial-library topology: %w", err)
	}
	return shapes, nil
}

func (repository *Repository) exactInitialLibraryReplay(ctx context.Context, transaction pgx.Tx, actorUserID string,
	library NewLibrary, shape initialLibraryShape,
) (Membership, error) {
	if shape.libraryKey != initialLibraryKey || shape.name != library.Name || shape.language != library.Language ||
		shape.originalStoreKey != repository.managedOriginalStoreKey || shape.originalStoreKind != "local" || shape.originalStoreState != "active" ||
		shape.previewStoreKey != repository.previewStoreKey || shape.previewStoreKind != "local" || shape.previewStoreState != "active" {
		return Membership{}, ErrConflict
	}
	var role, state, precision, createdBy string
	var revision int64
	err := transaction.QueryRow(ctx, `
		SELECT role, state, location_precision, membership_revision, COALESCE(created_by::text, '')
		FROM carlina.library_memberships
		WHERE library_id = $1::uuid AND user_id = $2::uuid
		FOR SHARE`, shape.libraryID, actorUserID).Scan(&role, &state, &precision, &revision, &createdBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return Membership{}, ErrConflict
	}
	if err != nil {
		return Membership{}, fmt.Errorf("inspect initial-library owner membership: %w", err)
	}
	if role != MembershipRoleOwner || state != "active" || precision != string(LocationExact) || revision != 1 || createdBy != actorUserID {
		return Membership{}, ErrConflict
	}
	return Membership{LibraryID: shape.libraryID, LibraryKey: shape.libraryKey, LibraryName: shape.name,
		Role: role, LocationPrecision: LocationPrecision(precision), Revision: revision}, nil
}

func ensureInitialLocalStore(ctx context.Context, transaction pgx.Tx, backendKey string) (string, error) {
	var storeID string
	err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.stores (backend_key, kind)
		VALUES ($1, 'local')
		ON CONFLICT (backend_key) DO NOTHING
		RETURNING store_id::text`, backendKey).Scan(&storeID)
	if err == nil {
		return storeID, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("upsert initial-library store: %w", err)
	}
	var kind, state string
	if err := transaction.QueryRow(ctx, `
		SELECT store_id::text, kind, state
		FROM carlina.stores
		WHERE backend_key = $1
		FOR SHARE`, backendKey).Scan(&storeID, &kind, &state); err != nil {
		return "", fmt.Errorf("verify initial-library store: %w", err)
	}
	if kind != "local" || state != "active" {
		return "", ErrConflict
	}
	return storeID, nil
}

func (repository *Repository) requireCurrentAdminSessionLocked(ctx context.Context, transaction pgx.Tx, session Session) error {
	if !uuidPattern.MatchString(session.ID) || !uuidPattern.MatchString(session.User.ID) || session.User.AuthRevision < 1 {
		return ErrUnauthenticated
	}
	now := repository.now().UTC()
	var sessionRevision, userRevision int64
	var state, role string
	err := transaction.QueryRow(ctx, `
		SELECT s.auth_revision, u.auth_revision, u.state, u.system_role
		FROM carlina.sessions AS s
		JOIN carlina.users AS u ON u.user_id = s.user_id
		WHERE s.session_id = $1::uuid AND s.user_id = $2::uuid
		  AND s.revoked_at IS NULL
		  AND s.idle_expires_at > $3 AND s.absolute_expires_at > $3
		FOR SHARE OF u, s`, session.ID, session.User.ID, now).Scan(&sessionRevision, &userRevision, &state, &role)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrUnauthenticated
	}
	if err != nil {
		return fmt.Errorf("validate current administrator session: %w", err)
	}
	if sessionRevision != session.User.AuthRevision || userRevision != session.User.AuthRevision {
		return ErrUnauthenticated
	}
	if state != "active" || role != SystemRoleAdmin {
		return ErrForbidden
	}
	return nil
}

func (repository *Repository) initialLibraryStoresConfigured() bool {
	return repository.managedOriginalStoreKey != repository.previewStoreKey &&
		onboardingStoreKeyValid(repository.managedOriginalStoreKey) && onboardingStoreKeyValid(repository.previewStoreKey)
}

func onboardingStoreKeyValid(key string) bool {
	if len(key) == 0 || len(key) > 100 {
		return false
	}
	for index, character := range key {
		if (character >= 'a' && character <= 'z') || (index > 0 && character >= '0' && character <= '9') ||
			(index > 0 && (character == '.' || character == '_' || character == '-')) {
			continue
		}
		return false
	}
	return true
}

// checked returns the library as it is stored. The database knows the languages, too.
func (library NewLibrary) checked() (NewLibrary, error) {
	name, err := normalizeInitialLibraryName(library.Name)
	if err != nil {
		return NewLibrary{}, err
	}
	switch library.Language {
	case "":
		library.Language = "en"
	case "en", "pl":
	default:
		return NewLibrary{}, fmt.Errorf(`%w: the tags of a new library can be in "en" or "pl"`, ErrInvalidInput)
	}
	library.Name = name
	return library, nil
}

func normalizeInitialLibraryName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || !utf8.ValidString(name) || utf8.RuneCountInString(name) > 200 {
		return "", ErrInvalidInput
	}
	return name, nil
}
