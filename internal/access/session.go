package access

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// ErrSignedOut means that a session has ended while its request was on the way.
var ErrSignedOut = errors.New("the session has ended")

// RequireSession holds the session and the account of a person until the end of the
// transaction. It comes before all other locks. PostgreSQL locks in the order in which
// the names stand after OF. The account has to be first, because whatever ends the
// sessions of a person begins with it. That holds for every such query.
func RequireSession(ctx context.Context, transaction pgx.Tx, userID, sessionID string) error {
	var live bool
	err := transaction.QueryRow(ctx, `
		SELECT TRUE FROM carlina.sessions AS session JOIN carlina.users AS person ON person.user_id = session.user_id
		WHERE session.session_id = NULLIF($1, '')::uuid AND session.user_id = $2::uuid AND session.revoked_at IS NULL
		  AND session.auth_revision = person.auth_revision AND person.state = 'active'
		  AND session.idle_expires_at > clock_timestamp() AND session.absolute_expires_at > clock_timestamp()
		FOR SHARE OF person, session`, sessionID, userID).Scan(&live)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrSignedOut
	}
	if err != nil {
		return fmt.Errorf("check the session: %w", err)
	}
	return nil
}
