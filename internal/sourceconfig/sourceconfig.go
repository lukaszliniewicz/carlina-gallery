// Package sourceconfig owns the small database-authoritative Nextcloud server
// selection. It contains no connector credential, DAV path, or
// process-environment fallback.
package sourceconfig

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrInvalidInput  = errors.New("invalid nextcloud runtime authority")
	ErrConflict      = errors.New("nextcloud runtime authority conflict")
	ErrUninitialized = errors.New("nextcloud runtime authority is uninitialized")
	ErrUnavailable   = errors.New("nextcloud runtime authority is unavailable")
)

// Snapshot is the complete safe active-selection projection. An initialized
// authority with no selected origin has Active false and generation zero.
type Snapshot struct {
	Active              bool
	Generation          int64
	SelectionRevisionID string
	OriginRevisionID    string
	Origin              string
}

// ReadSupported is the supported-process boundary. A legacy environment URL
// is a competing authority and is rejected even if it happens to equal the
// database selection.
func ReadSupported(ctx context.Context, pool *pgxpool.Pool, legacyEnvironmentOrigin string) (Snapshot, error) {
	if legacyEnvironmentOrigin != "" {
		return Snapshot{}, ErrConflict
	}
	return ReadActive(ctx, pool)
}

// InitializeEmptyIfFreshTx is the authority-aware public migration boundary.
// It preserves one complete existing schema-16 authority exactly, but seals a
// genuinely fresh installation as initialized and inactive so an administrator
// can stage, validate and activate an origin later. It never guesses or
// retargets an existing origin from a URL-shaped value.
func InitializeEmptyIfFreshTx(ctx context.Context, tx pgx.Tx) error {
	if ctx == nil || tx == nil {
		return ErrInvalidInput
	}
	var initialized bool
	var generation int64
	var activeOrigin, revisionID *string
	if err := tx.QueryRow(ctx, `
		SELECT nextcloud_authority_initialized,nextcloud_runtime_generation,
		       nextcloud_runtime_origin,nextcloud_runtime_revision_id::text
		FROM carlina.installation WHERE singleton FOR UPDATE`).Scan(&initialized, &generation, &activeOrigin, &revisionID); err != nil {
		return ErrUnavailable
	}
	hasExactPin, err := runtimeOriginPinColumnExists(ctx, tx)
	if err != nil {
		return ErrUnavailable
	}
	stored, err := readAllowedOrigins(ctx, tx)
	if err != nil || !validOrigins(stored) {
		return ErrConflict
	}
	if initialized {
		if (generation == 0 && (activeOrigin != nil || revisionID != nil)) || (generation > 0 && (activeOrigin == nil || revisionID == nil)) {
			return ErrConflict
		}
		if generation == 0 {
			return nil
		}
		if hasExactPin {
			exact, err := validPinnedCurrentSelection(ctx, tx, *revisionID, generation, *activeOrigin)
			if err != nil || !exact {
				return ErrConflict
			}
			return nil
		}
		// Before schema 71 adds the exact origin pin, schema 16 remains tied to
		// its sealed bootstrap list. This is the only path that consults it.
		if !validExistingSelection(generation, activeOrigin, stored) {
			return ErrConflict
		}
		return nil
	}
	if generation != 0 || activeOrigin != nil || revisionID != nil || len(stored) != 0 {
		return ErrConflict
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.installation SET nextcloud_authority_initialized=true WHERE singleton AND NOT nextcloud_authority_initialized`); err != nil {
		return ErrUnavailable
	}
	return nil
}

func runtimeOriginPinColumnExists(ctx context.Context, tx pgx.Tx) (bool, error) {
	var exists bool
	err := tx.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1
			FROM pg_catalog.pg_attribute AS attribute
			JOIN pg_catalog.pg_class AS relation ON relation.oid=attribute.attrelid
			JOIN pg_catalog.pg_namespace AS namespace ON namespace.oid=relation.relnamespace
			WHERE namespace.nspname='carlina' AND relation.relname='nextcloud_runtime_revisions'
			  AND attribute.attname='origin_revision_id' AND attribute.attnum>0 AND NOT attribute.attisdropped
		)`).Scan(&exists)
	return exists, err
}

func validPinnedCurrentSelection(ctx context.Context, tx pgx.Tx, revisionID string, generation int64, origin string) (bool, error) {
	var exact bool
	err := tx.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1
			FROM carlina.installation AS installation
			JOIN carlina.nextcloud_runtime_revisions AS runtime
			  ON runtime.revision_id=installation.nextcloud_runtime_revision_id
			JOIN carlina.nextcloud_origin_pin_witnesses AS witness
			  ON witness.origin_revision_id=runtime.origin_revision_id
			 AND witness.canonical_origin=runtime.origin
			JOIN carlina.nextcloud_origin_lifecycle_heads AS lifecycle_head
			  ON lifecycle_head.origin_id=witness.origin_id
			 AND lifecycle_head.canonical_origin=witness.canonical_origin
			JOIN carlina.nextcloud_origin_lifecycle_revisions AS lifecycle
			  ON lifecycle.lifecycle_revision_id=lifecycle_head.lifecycle_revision_id
			 AND lifecycle.lifecycle_generation=lifecycle_head.lifecycle_generation
			 AND lifecycle.origin_id=lifecycle_head.origin_id
			 AND lifecycle.origin_revision_id=runtime.origin_revision_id
			 AND lifecycle.state=lifecycle_head.state
			JOIN carlina.nextcloud_origin_authority_head AS authority_head ON authority_head.singleton
			JOIN carlina.nextcloud_origin_authority_memberships AS membership
			  ON membership.authority_generation=authority_head.authority_generation
			 AND membership.origin_id=lifecycle_head.origin_id
			 AND membership.canonical_origin=lifecycle_head.canonical_origin
			 AND membership.lifecycle_revision_id=lifecycle_head.lifecycle_revision_id
			 AND membership.lifecycle_generation=lifecycle_head.lifecycle_generation
			 AND membership.state=lifecycle_head.state
			WHERE installation.singleton AND installation.nextcloud_authority_initialized
			  AND installation.nextcloud_runtime_revision_id=$1::uuid
			  AND installation.nextcloud_runtime_generation=$2
			  AND installation.nextcloud_runtime_origin=$3
			  AND runtime.generation=$2 AND runtime.origin=$3
			  AND lifecycle.state IN ('active','paused')
			  AND lifecycle.validation_state IN ('unvalidated_bootstrap','validated')
		)`, revisionID, generation, origin).Scan(&exact)
	return exact, err
}

// ReadActive reads one internally consistent active pointer and refuses any
// malformed or unallowlisted database state. It does not cache across calls.
func ReadActive(ctx context.Context, pool *pgxpool.Pool) (Snapshot, error) {
	if ctx == nil || pool == nil {
		return Snapshot{}, ErrUnavailable
	}
	var initialized, pinned bool
	var generation, revisionGeneration int64
	var origin, revisionOrigin, revisionID, originRevisionID *string
	err := pool.QueryRow(ctx, `
		SELECT installation.nextcloud_authority_initialized,
		       installation.nextcloud_runtime_generation,
		       installation.nextcloud_runtime_origin,
		       installation.nextcloud_runtime_revision_id::text,
		       COALESCE(revision.generation, 0),
		       revision.origin,
		       revision.origin_revision_id::text,
		       (witness.origin_revision_id IS NOT NULL)
		FROM carlina.installation AS installation
		LEFT JOIN carlina.nextcloud_runtime_revisions AS revision
		  ON revision.revision_id = installation.nextcloud_runtime_revision_id
		LEFT JOIN carlina.nextcloud_origin_pin_witnesses AS witness
		  ON witness.origin_revision_id=revision.origin_revision_id
		 AND witness.canonical_origin=installation.nextcloud_runtime_origin
		WHERE installation.singleton`).Scan(
		&initialized, &generation, &origin, &revisionID, &revisionGeneration, &revisionOrigin, &originRevisionID, &pinned)
	if err != nil {
		return Snapshot{}, ErrUnavailable
	}
	if !initialized {
		return Snapshot{}, ErrUninitialized
	}
	if generation == 0 {
		if origin != nil || revisionID != nil || revisionOrigin != nil || originRevisionID != nil || revisionGeneration != 0 || pinned {
			return Snapshot{}, ErrConflict
		}
		return Snapshot{}, nil
	}
	if generation < 1 || origin == nil || revisionID == nil || originRevisionID == nil || !uuidShape(*revisionID) || !uuidShape(*originRevisionID) || revisionOrigin == nil ||
		revisionGeneration != generation || *revisionOrigin != *origin || !pinned || !validCanonicalOrigin(*origin) {
		return Snapshot{}, ErrConflict
	}
	return Snapshot{Active: true, Generation: generation, SelectionRevisionID: *revisionID, OriginRevisionID: *originRevisionID, Origin: *origin}, nil
}

func uuidShape(value string) bool {
	if len(value) != 36 {
		return false
	}
	for index, character := range value {
		if index == 8 || index == 13 || index == 18 || index == 23 {
			if character != '-' {
				return false
			}
			continue
		}
		if !((character >= '0' && character <= '9') || (character >= 'a' && character <= 'f') || (character >= 'A' && character <= 'F')) {
			return false
		}
	}
	return true
}

func readAllowedOrigins(ctx context.Context, tx pgx.Tx) ([]string, error) {
	rows, err := tx.Query(ctx, `
		SELECT origin
		FROM carlina.nextcloud_allowed_origins
		ORDER BY ordinal`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]string, 0, 4)
	for rows.Next() {
		var origin string
		if err := rows.Scan(&origin); err != nil {
			return nil, err
		}
		result = append(result, origin)
	}
	return result, rows.Err()
}

func validExistingSelection(generation int64, activeOrigin *string, origins []string) bool {
	if generation == 0 {
		return activeOrigin == nil
	}
	if generation < 1 || activeOrigin == nil {
		return false
	}
	for _, origin := range origins {
		if origin == *activeOrigin {
			return true
		}
	}
	return false
}

func validOrigins(origins []string) bool {
	if origins == nil || len(origins) > 64 {
		return false
	}
	for index, origin := range origins {
		if !validCanonicalOrigin(origin) || (index > 0 && origins[index-1] >= origin) {
			return false
		}
	}
	return true
}

func validCanonicalOrigin(value string) bool {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" || parsed.User != nil || parsed.Path != "" ||
		parsed.RawPath != "" || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Opaque != "" {
		return false
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "https" && scheme != "http" {
		return false
	}
	hostname := strings.ToLower(parsed.Hostname())
	if !validOriginHost(hostname) {
		return false
	}
	port := parsed.Port()
	if port != "" {
		parsedPort, portErr := strconv.ParseUint(port, 10, 16)
		if portErr != nil || parsedPort == 0 || port != strconv.FormatUint(parsedPort, 10) ||
			(scheme == "https" && parsedPort == 443) || (scheme == "http" && parsedPort == 80) {
			return false
		}
	}
	if scheme == "http" && hostname != "localhost" {
		ip := net.ParseIP(hostname)
		if ip == nil || !ip.IsLoopback() {
			return false
		}
	}
	host := hostname
	if strings.Contains(hostname, ":") {
		host = "[" + hostname + "]"
	}
	if port != "" {
		host += ":" + port
	}
	return value == fmt.Sprintf("%s://%s", scheme, host)
}

func validOriginHost(host string) bool {
	if host == "localhost" || net.ParseIP(host) != nil {
		return true
	}
	if len(host) > 253 || strings.HasSuffix(host, ".") || strings.ContainsAny(host, " /:@[]\\") {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, character := range label {
			if !((character >= 'a' && character <= 'z') || (character >= '0' && character <= '9') || character == '-') {
				return false
			}
		}
	}
	return true
}
