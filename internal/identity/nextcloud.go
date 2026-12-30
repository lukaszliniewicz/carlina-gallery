package identity

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialpurpose"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
)

const (
	NextcloudFlowIntentLink  = "link"
	NextcloudFlowIntentLogin = "login"
	nextcloudFlowTTL         = 20 * time.Minute
	maxGlobalFlowStarts      = 60
	maxSessionFlows          = 3
	nextcloudMutationSeed    = 0x4361726c4e6341
)

type ConnectorAccount struct {
	ID              string         `json:"id"`
	Provider        string         `json:"provider"`
	ServerURL       string         `json:"server_url"`
	ExternalSubject string         `json:"external_subject"`
	LoginName       string         `json:"login_name"`
	DisplayName     string         `json:"display_name,omitempty"`
	Capabilities    map[string]any `json:"capabilities"`
	State           string         `json:"state"`
	CreatedAt       time.Time      `json:"created_at"`
	VerifiedAt      time.Time      `json:"verified_at"`
	UpdatedAt       time.Time      `json:"updated_at"`
}

type NextcloudFlow struct {
	ID        string    `json:"flow_id"`
	Intent    string    `json:"intent"`
	LoginURL  string    `json:"login_url"`
	ExpiresAt time.Time `json:"expires_at"`
}

// NextcloudServer is the server that an answer came from.
type NextcloudServer interface {
	URL() string
	Publication
}

// Publication belongs to an answer. Publish has to be the first statement of
// the transaction that stores it, and fails when another server has been saved
// in the meantime.
type Publication interface {
	Publish(context.Context, pgx.Tx) error
}

type NextcloudPoll struct {
	FlowID             string
	Intent             string
	ExpectedServerURL  string
	PollURL            string
	PollToken          []byte
	InitiatorSessionID string
	InitiatorUserID    string
	ExpiresAt          time.Time
}

type NextcloudAccountInput struct {
	ServerURL    string
	UserID       string
	LoginName    string
	DisplayName  string
	Email        string
	Capabilities map[string]any
}

type ConnectorCredential struct {
	// ID is known only for a mutation.
	ID          string
	Account     ConnectorAccount
	LoginName   string
	AppPassword []byte
	// Replaced is true for a mutation whose own password is gone. This is then
	// the password that the same account has now.
	Replaced bool
}

// RetiredConnectorCredential is an encrypted-at-rest app password that no
// longer backs an active connector. The Nextcloud coordinator retries remote
// deletion until the credential can be marked revoked locally.
type RetiredConnectorCredential struct {
	CredentialID string
	ConnectorID  string
	ServerURL    string
	LoginName    string
	AppPassword  []byte
}

// PendingNextcloudCredentialCleanup is an app password without an account that
// still has to be deleted from the server it belongs to.
type PendingNextcloudCredentialCleanup struct {
	CleanupID    string
	ServerURL    string
	OwnNetwork   bool
	LoginName    string
	AppPassword  []byte
	AttemptCount int
}

func (repository *Repository) CreateNextcloudFlow(ctx context.Context, session *Session, server NextcloudServer,
	loginURL, pollURL string, pollToken []byte, requestID string) (NextcloudFlow, string, error) {
	if repository.credentialCipher == nil {
		return NextcloudFlow{}, "", fmt.Errorf("Nextcloud credential encryption is not configured")
	}
	if err := validateExternalURL(server.URL(), 2048); err != nil {
		return NextcloudFlow{}, "", err
	}
	if err := validateExternalURL(loginURL, 4096); err != nil {
		return NextcloudFlow{}, "", err
	}
	if err := validateExternalURL(pollURL, 4096); err != nil {
		return NextcloudFlow{}, "", err
	}
	if !strings.HasPrefix(loginURL, server.URL()+"/") || !strings.HasPrefix(pollURL, server.URL()+"/") {
		return NextcloudFlow{}, "", ErrInvalidInput
	}
	if len(pollToken) < 32 || len(pollToken) > 4096 || !utf8.Valid(pollToken) {
		return NextcloudFlow{}, "", fmt.Errorf("%w: invalid Nextcloud poll token", ErrInvalidInput)
	}
	intent := NextcloudFlowIntentLogin
	actorUserID, actorSessionID := "", ""
	if session != nil {
		if !uuidPattern.MatchString(session.ID) || !uuidPattern.MatchString(session.User.ID) {
			return NextcloudFlow{}, "", ErrUnauthenticated
		}
		intent = NextcloudFlowIntentLink
		actorUserID, actorSessionID = session.User.ID, session.ID
	}

	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return NextcloudFlow{}, "", fmt.Errorf("begin Nextcloud flow: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := server.Publish(ctx, transaction); err != nil {
		return NextcloudFlow{}, "", err
	}
	now := repository.now().UTC()
	// Serialize the count and insert so the process-wide start limit remains a
	// real bound when several HTTP requests arrive concurrently.
	if _, err := transaction.Exec(ctx, `SELECT pg_advisory_xact_lock(112835336358537091)`); err != nil {
		return NextcloudFlow{}, "", fmt.Errorf("lock Nextcloud flow start limiter: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.nextcloud_login_flows
		SET state = 'expired', completed_at = $1, nonce = NULL, poll_token_ciphertext = NULL
		WHERE state = 'pending' AND expires_at <= $1`, now); err != nil {
		return NextcloudFlow{}, "", fmt.Errorf("expire old Nextcloud flows: %w", err)
	}
	var globalStarts int
	if err := transaction.QueryRow(ctx, `
		SELECT count(*) FROM carlina.nextcloud_login_flows
		WHERE created_at > ($1::timestamptz - interval '1 minute')`, now).Scan(&globalStarts); err != nil {
		return NextcloudFlow{}, "", fmt.Errorf("count Nextcloud flow starts: %w", err)
	}
	if globalStarts >= maxGlobalFlowStarts {
		return NextcloudFlow{}, "", ErrRateLimited
	}
	if session != nil {
		var valid bool
		if err := transaction.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM carlina.sessions AS s
				JOIN carlina.users AS u ON u.user_id = s.user_id
				WHERE s.session_id = $1::uuid AND s.user_id = $2::uuid
				  AND s.revoked_at IS NULL AND s.auth_revision = u.auth_revision
				  AND s.idle_expires_at > $3 AND s.absolute_expires_at > $3 AND u.state = 'active'
			)`, session.ID, session.User.ID, now).Scan(&valid); err != nil {
			return NextcloudFlow{}, "", fmt.Errorf("validate Nextcloud flow session: %w", err)
		}
		if !valid {
			return NextcloudFlow{}, "", ErrUnauthenticated
		}
		var pending int
		if err := transaction.QueryRow(ctx, `
			SELECT count(*) FROM carlina.nextcloud_login_flows
			WHERE initiated_by_session = $1::uuid AND state = 'pending'`, session.ID).Scan(&pending); err != nil {
			return NextcloudFlow{}, "", fmt.Errorf("count session Nextcloud flows: %w", err)
		}
		if pending >= maxSessionFlows {
			return NextcloudFlow{}, "", ErrRateLimited
		}
	}

	var flowID string
	if err := transaction.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&flowID); err != nil {
		return NextcloudFlow{}, "", fmt.Errorf("allocate Nextcloud flow identity: %w", err)
	}
	browserSecret, browserHash, err := newOpaqueSecret()
	if err != nil {
		return NextcloudFlow{}, "", err
	}
	nonce, ciphertext, err := repository.credentialCipher.Seal(nextcloudFlowPurpose(flowID), pollToken)
	if err != nil {
		return NextcloudFlow{}, "", fmt.Errorf("encrypt Nextcloud poll token: %w", err)
	}
	expiresAt := now.Add(nextcloudFlowTTL)
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.nextcloud_login_flows
			(flow_id, browser_secret_hash, expected_server_url, login_url, poll_url,
			 nonce, poll_token_ciphertext, initiated_by_session, created_at, expires_at)
		VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, NULLIF($8, '')::uuid, $9, $10)`,
		flowID, browserHash, server.URL(), loginURL, pollURL, nonce, ciphertext,
		actorSessionID, now, expiresAt); err != nil {
		return NextcloudFlow{}, "", fmt.Errorf("store Nextcloud login flow: %w", err)
	}
	if err := insertAudit(ctx, transaction, actorUserID, actorSessionID, "connector.nextcloud_flow_started",
		"nextcloud_flow", flowID, "success", requestID, map[string]any{"intent": intent}); err != nil {
		return NextcloudFlow{}, "", err
	}
	if err := transaction.Commit(ctx); err != nil {
		return NextcloudFlow{}, "", fmt.Errorf("commit Nextcloud login flow: %w", err)
	}
	return NextcloudFlow{ID: flowID, Intent: intent, LoginURL: loginURL, ExpiresAt: expiresAt}, browserSecret, nil
}

// CancelNextcloudFlow closes one browser-owned Login Flow without contacting
// the remote server. A concurrently issued app password is still disposed by
// the completion path because cancellation makes the local flow terminal.
func (repository *Repository) CancelNextcloudFlow(ctx context.Context, current *Session, flowID,
	browserSecret, requestID string) error {
	if !uuidPattern.MatchString(flowID) || !validOpaqueSecret(browserSecret) {
		return ErrUnauthenticated
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin Nextcloud flow cancellation: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck

	var initiated pgtype.Text
	var state string
	err = transaction.QueryRow(ctx, `
		SELECT initiated_by_session::text, state
		FROM carlina.nextcloud_login_flows
		WHERE flow_id = $1::uuid AND browser_secret_hash = $2
		FOR UPDATE`, flowID, hashSecret(browserSecret)).Scan(&initiated, &state)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrUnauthenticated
	}
	if err != nil {
		return fmt.Errorf("load Nextcloud flow for cancellation: %w", err)
	}

	intent := NextcloudFlowIntentLogin
	actorUserID, actorSessionID := "", ""
	now := repository.now().UTC()
	if initiated.Valid {
		intent = NextcloudFlowIntentLink
		if current == nil || current.ID != initiated.String ||
			!uuidPattern.MatchString(current.ID) || !uuidPattern.MatchString(current.User.ID) {
			return ErrForbidden
		}
		var valid bool
		if err := transaction.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM carlina.sessions AS s
				JOIN carlina.users AS u ON u.user_id = s.user_id
				WHERE s.session_id = $1::uuid AND s.user_id = $2::uuid
				  AND s.revoked_at IS NULL AND s.auth_revision = u.auth_revision
				  AND s.idle_expires_at > $3 AND s.absolute_expires_at > $3
				  AND u.state = 'active'
			)`, current.ID, current.User.ID, now).Scan(&valid); err != nil {
			return fmt.Errorf("validate Nextcloud cancellation session: %w", err)
		}
		if !valid {
			return ErrUnauthenticated
		}
		actorUserID, actorSessionID = current.User.ID, current.ID
	} else if current != nil {
		return ErrForbidden
	}

	if state == "cancelled" {
		return nil
	}
	if state != "pending" {
		return ErrConflict
	}
	result, err := transaction.Exec(ctx, `
		UPDATE carlina.nextcloud_login_flows
		SET state = 'cancelled', completed_at = $2, failure_code = NULL,
			nonce = NULL, poll_token_ciphertext = NULL
		WHERE flow_id = $1::uuid AND state = 'pending'`, flowID, now)
	if err != nil {
		return fmt.Errorf("cancel Nextcloud login flow: %w", err)
	}
	if result.RowsAffected() != 1 {
		return ErrConflict
	}
	if err := insertAudit(ctx, transaction, actorUserID, actorSessionID,
		"connector.nextcloud_flow_cancelled", "nextcloud_flow", flowID, "success", requestID,
		map[string]any{"intent": intent}); err != nil {
		return err
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit Nextcloud flow cancellation: %w", err)
	}
	return nil
}

func (repository *Repository) AcquireNextcloudFlow(ctx context.Context, current *Session, flowID,
	browserSecret string) (NextcloudPoll, error) {
	if repository.credentialCipher == nil || !uuidPattern.MatchString(flowID) || !validOpaqueSecret(browserSecret) {
		return NextcloudPoll{}, ErrUnauthenticated
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return NextcloudPoll{}, fmt.Errorf("begin Nextcloud poll: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	var poll NextcloudPoll
	var state string
	var nonce, ciphertext []byte
	var initiated pgtype.Text
	var attemptCount int
	err = transaction.QueryRow(ctx, `
		SELECT expected_server_url, poll_url, nonce, poll_token_ciphertext,
			initiated_by_session::text, state, attempt_count, expires_at
		FROM carlina.nextcloud_login_flows
		WHERE flow_id = $1::uuid AND browser_secret_hash = $2
		FOR UPDATE`, flowID, hashSecret(browserSecret)).Scan(
		&poll.ExpectedServerURL, &poll.PollURL, &nonce, &ciphertext,
		&initiated, &state, &attemptCount, &poll.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return NextcloudPoll{}, ErrUnauthenticated
	}
	if err != nil {
		return NextcloudPoll{}, fmt.Errorf("load Nextcloud login flow: %w", err)
	}
	defer wipeSecretBytes(nonce)
	defer wipeSecretBytes(ciphertext)
	poll.FlowID = flowID
	now := repository.now().UTC()
	if state != "pending" {
		return NextcloudPoll{}, ErrConflict
	}
	if !poll.ExpiresAt.After(now) {
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.nextcloud_login_flows
			SET state = 'expired', completed_at = $2, nonce = NULL, poll_token_ciphertext = NULL
			WHERE flow_id = $1::uuid AND state = 'pending'`, flowID, now); err != nil {
			return NextcloudPoll{}, fmt.Errorf("expire Nextcloud login flow: %w", err)
		}
		if err := transaction.Commit(ctx); err != nil {
			return NextcloudPoll{}, fmt.Errorf("commit Nextcloud flow expiration: %w", err)
		}
		return NextcloudPoll{}, ErrFlowExpired
	}
	if attemptCount >= 500 {
		return NextcloudPoll{}, ErrRateLimited
	}
	if initiated.Valid {
		poll.Intent = NextcloudFlowIntentLink
		poll.InitiatorSessionID = initiated.String
		if current == nil || current.ID != poll.InitiatorSessionID || !uuidPattern.MatchString(current.User.ID) {
			return NextcloudPoll{}, ErrForbidden
		}
		err = transaction.QueryRow(ctx, `
			SELECT s.user_id::text
			FROM carlina.sessions AS s
			JOIN carlina.users AS u ON u.user_id = s.user_id
			WHERE s.session_id = $1::uuid AND s.user_id = $2::uuid
			  AND s.revoked_at IS NULL AND s.auth_revision = u.auth_revision
			  AND s.idle_expires_at > $3 AND s.absolute_expires_at > $3 AND u.state = 'active'
			FOR SHARE OF u, s`,
			poll.InitiatorSessionID, current.User.ID, now).Scan(&poll.InitiatorUserID)
		if errors.Is(err, pgx.ErrNoRows) {
			return NextcloudPoll{}, ErrUnauthenticated
		}
		if err != nil {
			return NextcloudPoll{}, fmt.Errorf("validate Nextcloud poll session: %w", err)
		}
	} else {
		poll.Intent = NextcloudFlowIntentLogin
		if current != nil {
			return NextcloudPoll{}, ErrForbidden
		}
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.nextcloud_login_flows SET attempt_count = attempt_count + 1
		WHERE flow_id = $1::uuid AND state = 'pending'`, flowID); err != nil {
		return NextcloudPoll{}, fmt.Errorf("record Nextcloud poll attempt: %w", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return NextcloudPoll{}, fmt.Errorf("commit Nextcloud poll attempt: %w", err)
	}
	poll.PollToken, err = repository.credentialCipher.Open(nextcloudFlowPurpose(flowID), nonce, ciphertext)
	if err != nil {
		return NextcloudPoll{}, fmt.Errorf("decrypt Nextcloud poll token: %w", err)
	}
	return poll, nil
}

func (repository *Repository) FailNextcloudFlow(ctx context.Context, poll NextcloudPoll, code, requestID string) error {
	if !uuidPattern.MatchString(poll.FlowID) || !reasonPattern.MatchString(code) {
		return ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin Nextcloud flow failure: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	now := repository.now().UTC()
	result, err := transaction.Exec(ctx, `
		UPDATE carlina.nextcloud_login_flows
		SET state = 'failed', completed_at = $2, failure_code = $3, nonce = NULL,
			poll_token_ciphertext = NULL
		WHERE flow_id = $1::uuid AND state = 'pending'`, poll.FlowID, now, code)
	if err != nil {
		return fmt.Errorf("fail Nextcloud login flow: %w", err)
	}
	if result.RowsAffected() == 0 {
		return ErrConflict
	}
	if err := insertAudit(ctx, transaction, poll.InitiatorUserID, poll.InitiatorSessionID,
		"connector.nextcloud_flow_failed", "nextcloud_flow", poll.FlowID, "failure", requestID,
		map[string]any{"code": code, "intent": poll.Intent}); err != nil {
		return err
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit Nextcloud flow failure: %w", err)
	}
	return nil
}

func (repository *Repository) CompleteNextcloudFlow(ctx context.Context, server NextcloudServer, poll NextcloudPoll,
	accountInput NextcloudAccountInput, appPassword []byte, clientLabel, requestID string) (ConnectorAccount, *IssuedSession, error) {
	var issued *IssuedSession
	connector, err := database.Retry(ctx, func() (connector ConnectorAccount, err error) {
		connector, issued, err = repository.completeNextcloudFlowOnce(ctx, server, poll, accountInput, appPassword, clientLabel, requestID)
		return connector, err
	})
	if database.IsTransactionConflict(err) {
		return ConnectorAccount{}, nil, ErrConflict
	}
	return connector, issued, err
}

func (repository *Repository) completeNextcloudFlowOnce(ctx context.Context, server NextcloudServer, poll NextcloudPoll,
	accountInput NextcloudAccountInput, appPassword []byte, clientLabel, requestID string) (ConnectorAccount, *IssuedSession, error) {
	if repository.credentialCipher == nil || !uuidPattern.MatchString(poll.FlowID) ||
		(poll.Intent != NextcloudFlowIntentLink && poll.Intent != NextcloudFlowIntentLogin) ||
		accountInput.ServerURL != server.URL() {
		return ConnectorAccount{}, nil, ErrInvalidInput
	}
	if err := validateNextcloudAccountInput(accountInput, appPassword); err != nil {
		return ConnectorAccount{}, nil, err
	}
	displayName, email := normalizeExternalProfile(accountInput.DisplayName, accountInput.Email)
	capabilities := accountInput.Capabilities
	if capabilities == nil {
		capabilities = map[string]any{}
	}
	capabilityDocument, err := json.Marshal(capabilities)
	if err != nil || len(capabilityDocument) > 65536 || len(capabilityDocument) < 2 || capabilityDocument[0] != '{' {
		return ConnectorAccount{}, nil, fmt.Errorf("%w: invalid Nextcloud capabilities", ErrInvalidInput)
	}
	claimsDocument, err := json.Marshal(map[string]any{"login_name": accountInput.LoginName})
	if err != nil {
		return ConnectorAccount{}, nil, fmt.Errorf("encode Nextcloud identity claims: %w", err)
	}

	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return ConnectorAccount{}, nil, fmt.Errorf("begin Nextcloud completion: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := server.Publish(ctx, transaction); err != nil {
		return ConnectorAccount{}, nil, err
	}
	now := repository.now().UTC()
	var state, expectedServer string
	var flowExpiresAt time.Time
	var initiated pgtype.Text
	err = transaction.QueryRow(ctx, `
		SELECT state, expected_server_url, initiated_by_session::text, expires_at
		FROM carlina.nextcloud_login_flows WHERE flow_id = $1::uuid FOR UPDATE`, poll.FlowID).
		Scan(&state, &expectedServer, &initiated, &flowExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return ConnectorAccount{}, nil, ErrUnauthenticated
	}
	if err != nil {
		return ConnectorAccount{}, nil, fmt.Errorf("lock Nextcloud completion: %w", err)
	}
	if state != "pending" || !flowExpiresAt.After(now) || expectedServer != poll.ExpectedServerURL || expectedServer != accountInput.ServerURL {
		return ConnectorAccount{}, nil, ErrConflict
	}
	if initiated.Valid != (poll.Intent == NextcloudFlowIntentLink) ||
		(initiated.Valid && initiated.String != poll.InitiatorSessionID) {
		return ConnectorAccount{}, nil, ErrForbidden
	}

	// One gallery account at a time can use an account of Nextcloud. Rows of others
	// who have disconnected it stay theirs, with the folders they had.
	var identityID, identityUserID, identityState string
	err = transaction.QueryRow(ctx, `
		SELECT identity_id::text, user_id::text, state
		FROM carlina.external_identities
		WHERE provider = 'nextcloud' AND issuer = $1 AND subject = $2
		  AND (state = 'linked' OR user_id = NULLIF($3, '')::uuid)
		ORDER BY state = 'linked' DESC LIMIT 1
		FOR UPDATE`, accountInput.ServerURL, accountInput.UserID, poll.InitiatorUserID).
		Scan(&identityID, &identityUserID, &identityState)
	identityExists := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return ConnectorAccount{}, nil, fmt.Errorf("load Nextcloud external identity: %w", err)
	}

	var user User
	if poll.Intent == NextcloudFlowIntentLink {
		if identityExists && identityUserID != poll.InitiatorUserID {
			return ConnectorAccount{}, nil, ErrConflict
		}
		user, err = loadUserForSession(ctx, transaction, poll.InitiatorSessionID, poll.InitiatorUserID, now)
		if err != nil {
			return ConnectorAccount{}, nil, err
		}
		identityUserID = user.ID
	} else {
		if !identityExists || identityState != "linked" {
			return ConnectorAccount{}, nil, ErrUnlinkedIdentity
		}
		user, err = loadActiveUser(ctx, transaction, identityUserID)
		if err != nil {
			return ConnectorAccount{}, nil, err
		}
	}

	if identityExists {
		_, err = transaction.Exec(ctx, `
			UPDATE carlina.external_identities
			SET display_name = NULLIF($2, ''), email = NULLIF($3, ''), claims = $4::jsonb,
				state = 'linked', last_authenticated_at = $5, revoked_at = NULL
			WHERE identity_id = $1::uuid`, identityID, displayName, email, claimsDocument, now)
		if err != nil {
			return ConnectorAccount{}, nil, fmt.Errorf("update Nextcloud external identity: %w", err)
		}
	} else {
		err = transaction.QueryRow(ctx, `
			INSERT INTO carlina.external_identities
				(user_id, provider, issuer, subject, display_name, email, claims, last_authenticated_at)
			VALUES ($1::uuid, 'nextcloud', $2, $3, NULLIF($4, ''), NULLIF($5, ''), $6::jsonb, $7)
			RETURNING identity_id::text`, user.ID, accountInput.ServerURL, accountInput.UserID,
			displayName, email, claimsDocument, now).Scan(&identityID)
		if err != nil {
			if isNextcloudDuplicate(err) {
				return ConnectorAccount{}, nil, ErrConflict
			}
			return ConnectorAccount{}, nil, fmt.Errorf("create Nextcloud external identity: %w", err)
		}
	}

	var connector ConnectorAccount
	var existingUserID string
	err = transaction.QueryRow(ctx, `
		SELECT connector_account_id::text, user_id::text
		FROM carlina.connector_accounts
		WHERE provider = 'nextcloud' AND server_url = $1 AND external_subject = $2
		  AND (state <> 'revoked' OR user_id = $3::uuid)
		ORDER BY state <> 'revoked' DESC LIMIT 1
		FOR UPDATE`, accountInput.ServerURL, accountInput.UserID, user.ID).Scan(&connector.ID, &existingUserID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return ConnectorAccount{}, nil, fmt.Errorf("load Nextcloud connector: %w", err)
	}
	if err == nil && existingUserID != user.ID {
		return ConnectorAccount{}, nil, ErrConflict
	}
	if errors.Is(err, pgx.ErrNoRows) {
		err = transaction.QueryRow(ctx, `
			INSERT INTO carlina.connector_accounts
				(user_id, external_identity_id, provider, server_url, external_subject, login_name,
				 display_name, capabilities, state, created_at, verified_at, updated_at)
			VALUES ($1::uuid, $2::uuid, 'nextcloud', $3, $4, $5, NULLIF($6, ''), $7::jsonb,
				'active', $8, $8, $8)
			RETURNING connector_account_id::text`, user.ID, identityID, accountInput.ServerURL,
			accountInput.UserID, accountInput.LoginName, displayName, capabilityDocument, now).Scan(&connector.ID)
		if err != nil {
			if isNextcloudDuplicate(err) {
				return ConnectorAccount{}, nil, ErrConflict
			}
			return ConnectorAccount{}, nil, fmt.Errorf("create Nextcloud connector: %w", err)
		}
	} else {
		_, err = transaction.Exec(ctx, `
			UPDATE carlina.connector_accounts
			SET external_identity_id = $2::uuid, login_name = $3, display_name = NULLIF($4, ''),
				capabilities = $5::jsonb, state = 'active', verified_at = $6, updated_at = $6, revoked_at = NULL
			WHERE connector_account_id = $1::uuid`, connector.ID, identityID, accountInput.LoginName,
			displayName, capabilityDocument, now)
		if err != nil {
			return ConnectorAccount{}, nil, fmt.Errorf("update Nextcloud connector: %w", err)
		}
	}

	credentialUnchanged := false
	var activeNonce, activeCiphertext []byte
	activeErr := transaction.QueryRow(ctx, `
		SELECT nonce, ciphertext
		FROM carlina.connector_credentials
		WHERE connector_account_id = $1::uuid AND secret_kind = 'app_password' AND state = 'active'
		FOR UPDATE`, connector.ID).Scan(&activeNonce, &activeCiphertext)
	if activeErr == nil {
		activePassword, openErr := repository.credentialCipher.Open(
			nextcloudCredentialPurpose(connector.ID), activeNonce, activeCiphertext)
		wipeSecretBytes(activeNonce)
		wipeSecretBytes(activeCiphertext)
		if openErr != nil {
			return ConnectorAccount{}, nil, fmt.Errorf("decrypt active Nextcloud credential: %w", openErr)
		}
		credentialUnchanged = subtle.ConstantTimeCompare(activePassword, appPassword) == 1
		wipeSecretBytes(activePassword)
	} else if !errors.Is(activeErr, pgx.ErrNoRows) {
		return ConnectorAccount{}, nil, fmt.Errorf("load active Nextcloud credential: %w", activeErr)
	}

	// The supported app-password branch of Login Flow v2 can return an already
	// issued token. Keep the existing encrypted row when it is byte-identical:
	// retiring and remotely deleting that row would also revoke the credential
	// that remains active after this authentication.
	if credentialUnchanged {
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.connector_credentials SET last_used_at = $2
			WHERE connector_account_id = $1::uuid AND secret_kind = 'app_password' AND state = 'active'`,
			connector.ID, now); err != nil {
			return ConnectorAccount{}, nil, fmt.Errorf("refresh unchanged Nextcloud credential: %w", err)
		}
	} else {
		nonce, ciphertext, err := repository.credentialCipher.Seal(nextcloudCredentialPurpose(connector.ID), appPassword)
		if err != nil {
			return ConnectorAccount{}, nil, fmt.Errorf("encrypt Nextcloud app password: %w", err)
		}
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.connector_credentials
			SET state = 'superseded', revoked_at = $2
			WHERE connector_account_id = $1::uuid AND secret_kind = 'app_password' AND state = 'active'`,
			connector.ID, now); err != nil {
			return ConnectorAccount{}, nil, fmt.Errorf("supersede Nextcloud credential: %w", err)
		}
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.connector_credentials
				(connector_account_id, secret_kind, nonce, ciphertext, state, created_at)
			VALUES ($1::uuid, 'app_password', $2, $3, 'active', $4)`, connector.ID,
			nonce, ciphertext, now); err != nil {
			if isNextcloudDuplicate(err) {
				return ConnectorAccount{}, nil, ErrConflict
			}
			return ConnectorAccount{}, nil, fmt.Errorf("store Nextcloud credential: %w", err)
		}
	}
	if err := repository.keepNextcloudPassword(ctx, transaction, accountInput, appPassword, now); err != nil {
		return ConnectorAccount{}, nil, err
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.nextcloud_login_flows
		SET state = 'completed', completed_at = $2, failure_code = NULL, nonce = NULL,
			poll_token_ciphertext = NULL
		WHERE flow_id = $1::uuid AND state = 'pending'`, poll.FlowID, now); err != nil {
		return ConnectorAccount{}, nil, fmt.Errorf("complete Nextcloud flow: %w", err)
	}
	connector, err = scanConnectorAccount(transaction.QueryRow(ctx, `
		SELECT connector_account_id::text, provider, server_url, external_subject,
			login_name, COALESCE(display_name, ''), capabilities, state,
			created_at, verified_at, updated_at
		FROM carlina.connector_accounts
		WHERE connector_account_id = $1::uuid AND user_id = $2::uuid`, connector.ID, user.ID))
	if err != nil {
		return ConnectorAccount{}, nil, fmt.Errorf("load completed Nextcloud connector: %w", err)
	}
	if err := insertAudit(ctx, transaction, user.ID, poll.InitiatorSessionID, "connector.nextcloud_linked",
		"connector_account", connector.ID, "success", requestID,
		map[string]any{"intent": poll.Intent, "server": accountInput.ServerURL}); err != nil {
		return ConnectorAccount{}, nil, err
	}
	var issued *IssuedSession
	if poll.Intent == NextcloudFlowIntentLogin {
		value, err := repository.insertSession(ctx, transaction, user, clientLabel, now)
		if err != nil {
			return ConnectorAccount{}, nil, err
		}
		issued = &value
		if err := insertAudit(ctx, transaction, user.ID, value.Session.ID, "identity.login", "session",
			value.Session.ID, "success", requestID, map[string]any{"method": "nextcloud"}); err != nil {
			return ConnectorAccount{}, nil, err
		}
	}
	if err := transaction.Commit(ctx); err != nil {
		if isNextcloudDuplicate(err) {
			return ConnectorAccount{}, nil, ErrConflict
		}
		return ConnectorAccount{}, nil, fmt.Errorf("commit Nextcloud completion: %w", err)
	}
	return connector, issued, nil
}

func (repository *Repository) ListConnectorAccounts(ctx context.Context, userID string) ([]ConnectorAccount, error) {
	if !uuidPattern.MatchString(userID) {
		return nil, ErrInvalidInput
	}
	rows, err := repository.pool.Query(ctx, `
		SELECT c.connector_account_id::text, c.provider, c.server_url, c.external_subject,
			c.login_name, COALESCE(c.display_name, ''), c.capabilities, c.state,
			c.created_at, c.verified_at, c.updated_at
		FROM carlina.connector_accounts AS c
		JOIN carlina.users AS u ON u.user_id = c.user_id
		WHERE c.user_id = $1::uuid AND c.state <> 'revoked' AND u.state = 'active'
		ORDER BY c.created_at, c.connector_account_id`, userID)
	if err != nil {
		return nil, fmt.Errorf("list connector accounts: %w", err)
	}
	defer rows.Close()
	accounts := make([]ConnectorAccount, 0)
	for rows.Next() {
		account, err := scanConnectorAccount(rows)
		if err != nil {
			return nil, fmt.Errorf("scan connector account: %w", err)
		}
		accounts = append(accounts, account)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list connector accounts: %w", err)
	}
	return accounts, nil
}

func (repository *Repository) LoadNextcloudCredential(ctx context.Context, session Session,
	connectorID string) (ConnectorCredential, error) {
	if repository.credentialCipher == nil || !uuidPattern.MatchString(session.ID) || !uuidPattern.MatchString(session.User.ID) ||
		!uuidPattern.MatchString(connectorID) {
		return ConnectorCredential{}, ErrUnauthenticated
	}
	now := repository.now().UTC()
	row := repository.pool.QueryRow(ctx, `
		SELECT c.connector_account_id::text, c.provider, c.server_url, c.external_subject,
			c.login_name, COALESCE(c.display_name, ''), c.capabilities, c.state,
			c.created_at, c.verified_at, c.updated_at,
			c.login_name, k.nonce, k.ciphertext
		FROM carlina.connector_accounts AS c
		JOIN carlina.connector_credentials AS k ON k.connector_account_id = c.connector_account_id
		JOIN carlina.sessions AS s ON s.user_id = c.user_id
		JOIN carlina.users AS u ON u.user_id = c.user_id
		WHERE c.connector_account_id = $1::uuid AND c.user_id = $2::uuid AND c.provider = 'nextcloud'
		  AND c.state = 'active' AND k.secret_kind = 'app_password' AND k.state = 'active'
		  AND s.session_id = $3::uuid AND s.revoked_at IS NULL AND s.auth_revision = u.auth_revision
		  AND s.idle_expires_at > $4 AND s.absolute_expires_at > $4 AND u.state = 'active'`,
		connectorID, session.User.ID, session.ID, now)
	return repository.openNextcloudCredential(ctx, row, connectorID, now)
}

// LoadNextcloudCredentialForWorker opens one active credential for a trusted
// fenced worker. Authorization remains anchored in the worker's source-target
// query; this method independently requires the connector and the credential
// to remain active at the instant the envelope is opened. It does not ask whether
// the person can sign in: others still open the originals of their photos.
func (repository *Repository) LoadNextcloudCredentialForWorker(ctx context.Context,
	connectorID string) (ConnectorCredential, error) {
	if repository.credentialCipher == nil || !uuidPattern.MatchString(connectorID) {
		return ConnectorCredential{}, ErrForbidden
	}
	now := repository.now().UTC()
	row := repository.pool.QueryRow(ctx, `
		SELECT c.connector_account_id::text, c.provider, c.server_url, c.external_subject,
			c.login_name, COALESCE(c.display_name, ''), c.capabilities, c.state,
			c.created_at, c.verified_at, c.updated_at,
			c.login_name, k.nonce, k.ciphertext
		FROM carlina.connector_accounts AS c
		JOIN carlina.connector_credentials AS k ON k.connector_account_id = c.connector_account_id
		WHERE c.connector_account_id = $1::uuid AND c.provider = 'nextcloud'
		  AND c.state = 'active' AND k.secret_kind = 'app_password' AND k.state = 'active'`, connectorID)
	return repository.openNextcloudCredential(ctx, row, connectorID, now)
}

// LoadNextcloudCredentialForPinnedMutation opens the password that a trash or
// restore was requested with, also after the account has got a new one. When it
// has been removed, it opens the present password of the account instead.
func (repository *Repository) LoadNextcloudCredentialForPinnedMutation(ctx context.Context, connectorID, credentialID string) (ConnectorCredential, error) {
	if repository.credentialCipher == nil || !uuidPattern.MatchString(connectorID) || !uuidPattern.MatchString(credentialID) {
		return ConnectorCredential{}, ErrForbidden
	}
	row := repository.pool.QueryRow(ctx, `
		SELECT c.connector_account_id::text, c.provider, c.server_url, c.external_subject,
			c.login_name, COALESCE(c.display_name, ''), c.capabilities, c.state,
			c.created_at, c.verified_at, c.updated_at,
			c.login_name, k.nonce, k.ciphertext, k.credential_id::text
		FROM carlina.connector_accounts AS c
		JOIN carlina.connector_credentials AS k ON k.connector_account_id = c.connector_account_id
		WHERE c.connector_account_id = $1::uuid AND c.provider = 'nextcloud' AND c.state = 'active'
		  AND k.secret_kind = 'app_password'
		  AND ((k.credential_id = $2::uuid AND k.state IN ('active', 'superseded'))
			OR (k.state = 'active' AND EXISTS (
				SELECT 1 FROM carlina.connector_credentials AS requested
				WHERE requested.credential_id = $2::uuid AND requested.connector_account_id = c.connector_account_id
				  AND requested.state = 'revoked')))`, connectorID, credentialID)
	var openedID string
	credential, err := repository.openNextcloudCredential(ctx, row, connectorID, repository.now().UTC(), &openedID)
	credential.ID, credential.Replaced = openedID, openedID != credentialID
	return credential, err
}

// RecordRejectedNextcloudPassword makes sure that Nextcloud is not asked again
// with a password that it has rejected. One that the account has replaced is
// forgotten, and what it was kept for goes on with the present one. If it is the
// present one, the account waits until its owner connects it again.
func (repository *Repository) RecordRejectedNextcloudPassword(ctx context.Context, answer Publication, credentialID string) error {
	if !uuidPattern.MatchString(credentialID) {
		return ErrInvalidInput
	}
	return pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		if err := answer.Publish(ctx, transaction); err != nil {
			return err
		}
		// Somebody can be connecting the account at this moment. They lock it first too, and
		// what comes next has to see their new password.
		if _, err := transaction.Exec(ctx, `
			SELECT FROM carlina.connector_accounts WHERE connector_account_id = (
				SELECT connector_account_id FROM carlina.connector_credentials WHERE credential_id = $1::uuid)
			FOR UPDATE`, credentialID); err != nil {
			return fmt.Errorf("lock a Nextcloud account: %w", err)
		}
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.connector_credentials
			SET state = 'revoked', revoked_at = $2, nonce = NULL, ciphertext = NULL
			WHERE credential_id = $1::uuid AND state = 'superseded'`, credentialID, repository.now().UTC()); err != nil {
			return fmt.Errorf("forget a rejected Nextcloud password: %w", err)
		}
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.connector_accounts AS account
			SET state = 'reauthorization_required', updated_at = $2
			FROM carlina.connector_credentials AS credential
			WHERE credential.credential_id = $1::uuid AND credential.state = 'active'
			  AND account.connector_account_id = credential.connector_account_id AND account.state = 'active'`,
			credentialID, repository.now().UTC()); err != nil {
			return fmt.Errorf("ask for another Nextcloud password: %w", err)
		}
		return nil
	})
}

// keepNextcloudPassword makes sure that the password with which somebody has just connected
// an account is not deleted from Nextcloud as an old one. They can have used it before, or
// somebody else for the same account, and the gallery could not delete it yet.
func (repository *Repository) keepNextcloudPassword(ctx context.Context, transaction pgx.Tx, account NextcloudAccountInput,
	appPassword []byte, now time.Time) error {
	type retired struct {
		ID, ConnectorID   string
		Nonce, Ciphertext []byte
	}
	rows, _ := transaction.Query(ctx, `
		SELECT credential.credential_id::text, credential.connector_account_id::text, credential.nonce, credential.ciphertext
		FROM carlina.connector_credentials AS credential
		JOIN carlina.connector_accounts AS account ON account.connector_account_id = credential.connector_account_id
		WHERE account.provider = 'nextcloud' AND account.server_url = $1 AND account.external_subject = $2
		  AND credential.secret_kind = 'app_password' AND credential.state = 'superseded'
		ORDER BY credential.credential_id FOR UPDATE OF credential`, account.ServerURL, account.UserID)
	old, err := pgx.CollectRows(rows, pgx.RowToStructByPos[retired])
	if err != nil {
		return fmt.Errorf("read earlier Nextcloud passwords: %w", err)
	}
	var same []string
	for _, credential := range old {
		// One that cannot be read cannot be deleted from Nextcloud either.
		password, err := repository.credentialCipher.Open(nextcloudCredentialPurpose(credential.ConnectorID), credential.Nonce, credential.Ciphertext)
		if err == nil && subtle.ConstantTimeCompare(password, appPassword) == 1 {
			same = append(same, credential.ID)
		}
		wipeSecretBytes(password)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.connector_credentials
		SET state = 'revoked', revoked_at = $2, nonce = NULL, ciphertext = NULL
		WHERE credential_id = ANY($1::uuid[])`, same, now); err != nil {
		return fmt.Errorf("keep a Nextcloud password that is used again: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		DELETE FROM carlina.nextcloud_credential_cleanups
		WHERE secret_hash = $1 AND server_url = $2 AND state = 'pending'`, hashSecretBytes(appPassword), account.ServerURL); err != nil {
		return fmt.Errorf("keep a Nextcloud password that was to be deleted: %w", err)
	}
	return nil
}

func (repository *Repository) openNextcloudCredential(ctx context.Context, row pgx.Row, connectorID string,
	now time.Time, further ...any) (ConnectorCredential, error) {
	var credential ConnectorCredential
	var nonce, ciphertext []byte
	var capabilityDocument []byte
	err := row.Scan(append([]any{&credential.Account.ID, &credential.Account.Provider, &credential.Account.ServerURL,
		&credential.Account.ExternalSubject, &credential.Account.LoginName, &credential.Account.DisplayName,
		&capabilityDocument, &credential.Account.State, &credential.Account.CreatedAt,
		&credential.Account.VerifiedAt, &credential.Account.UpdatedAt,
		&credential.LoginName, &nonce, &ciphertext}, further...)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return ConnectorCredential{}, ErrForbidden
	}
	if err != nil {
		return ConnectorCredential{}, fmt.Errorf("load Nextcloud connector credential: %w", err)
	}
	defer wipeSecretBytes(nonce)
	defer wipeSecretBytes(ciphertext)
	if err := json.Unmarshal(capabilityDocument, &credential.Account.Capabilities); err != nil {
		return ConnectorCredential{}, fmt.Errorf("decode connector capabilities: %w", err)
	}
	credential.AppPassword, err = repository.credentialCipher.Open(nextcloudCredentialPurpose(connectorID), nonce, ciphertext)
	if err != nil {
		return ConnectorCredential{}, fmt.Errorf("decrypt Nextcloud app password: %w", err)
	}
	repository.touchNextcloudCredentialLastUsed(ctx, connectorID, now)
	return credential, nil
}

// touchNextcloudCredentialLastUsed records when a password was last used. A
// read stays successful when the time cannot be stored.
func (repository *Repository) touchNextcloudCredentialLastUsed(ctx context.Context, connectorID string, now time.Time) {
	_, _ = repository.pool.Exec(ctx, `
		UPDATE carlina.connector_credentials SET last_used_at = $2
		WHERE connector_account_id = $1::uuid AND secret_kind = 'app_password' AND state = 'active'`, connectorID, now)
}

func (repository *Repository) RevokeNextcloudConnector(ctx context.Context, session Session,
	connectorID, requestID string) error {
	if !uuidPattern.MatchString(session.ID) || !uuidPattern.MatchString(session.User.ID) || !uuidPattern.MatchString(connectorID) {
		return ErrInvalidInput
	}
	_, err := database.Retry(ctx, func() (struct{}, error) {
		return struct{}{}, repository.revokeNextcloudConnectorOnce(ctx, session, connectorID, requestID)
	})
	if database.IsTransactionConflict(err) {
		return ErrConflict
	}
	return err
}

func (repository *Repository) revokeNextcloudConnectorOnce(ctx context.Context, session Session,
	connectorID, requestID string) error {
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin connector revocation: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := LockNextcloudConnectorMutation(ctx, transaction, connectorID); err != nil {
		return err
	}
	now := repository.now().UTC()
	if _, err := loadUserForSession(ctx, transaction, session.ID, session.User.ID, now); err != nil {
		return err
	}
	if err := lockNextcloudConnectorSourceBindings(ctx, transaction, connectorID); err != nil {
		return err
	}
	// A trash or restore that has been sent may still need its password to learn
	// what became of it, so the account cannot be disconnected before. When the
	// password is gone or Nextcloud rejects it, the operation is given up instead.
	var held int
	err = transaction.QueryRow(ctx, `SELECT 1 FROM carlina.nextcloud_mutation_credential_holds h JOIN carlina.nextcloud_mutation_targets t ON t.mutation_id=h.mutation_id AND t.credential_id=h.credential_id JOIN carlina.connector_credentials c ON c.credential_id=h.credential_id JOIN carlina.connector_accounts a ON a.connector_account_id=c.connector_account_id WHERE t.connector_account_id=$1::uuid AND h.released_at IS NULL AND c.state<>'revoked' AND a.state='active' LIMIT 1 FOR UPDATE OF h`, connectorID).Scan(&held)
	if err == nil {
		return ErrConflict
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("lock Nextcloud mutation credential holds: %w", err)
	}
	result, err := transaction.Exec(ctx, `
		UPDATE carlina.connector_accounts
		SET state = 'revoked', revoked_at = $3, updated_at = $3
		WHERE connector_account_id = $1::uuid AND user_id = $2::uuid AND state <> 'revoked'`,
		connectorID, session.User.ID, now)
	if err != nil {
		return fmt.Errorf("revoke Nextcloud connector: %w", err)
	}
	if result.RowsAffected() == 0 {
		return ErrConflict
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.external_identities AS e
		SET state = 'revoked', revoked_at = $3
		FROM carlina.connector_accounts AS c
		WHERE c.connector_account_id = $1::uuid AND c.user_id = $2::uuid
		  AND e.identity_id = c.external_identity_id AND e.user_id = c.user_id
		  AND e.provider = 'nextcloud' AND e.state = 'linked'`, connectorID, session.User.ID, now); err != nil {
		return fmt.Errorf("revoke Nextcloud external identity: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.connector_credentials SET state = 'superseded', revoked_at = $2
		WHERE connector_account_id = $1::uuid AND state = 'active'`, connectorID, now); err != nil {
		return fmt.Errorf("revoke Nextcloud credentials: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		DELETE FROM carlina.change_listeners WHERE connector_account_id = $1::uuid`, connectorID); err != nil {
		return fmt.Errorf("tell Nextcloud nothing more: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.source_grants
		SET state = 'revoked', revoked_at = $2, updated_at = $2, grant_revision = grant_revision + 1
		WHERE connector_account_id = $1::uuid AND state = 'active'`, connectorID, now); err != nil {
		return fmt.Errorf("revoke Nextcloud source grants: %w", err)
	}
	if err := insertAudit(ctx, transaction, session.User.ID, session.ID, "connector.nextcloud_revoked",
		"connector_account", connectorID, "success", requestID, map[string]any{}); err != nil {
		return err
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit connector revocation: %w", err)
	}
	return nil
}

// LockNextcloudConnectorMutation is the database-wide first lock for
// operations that can create or revoke source bindings for one connector.
// Existing binding locks follow it and connector/grant/credential row locks
// follow those. Publication need not take this advisory lock because every
// supported binding-set writer waits on the existing binding before changing
// the connector witnesses that publication subsequently share-locks.
func LockNextcloudConnectorMutation(ctx context.Context, transaction pgx.Tx, connectorID string) error {
	if !uuidPattern.MatchString(connectorID) {
		return ErrInvalidInput
	}
	if _, err := transaction.Exec(ctx, `
		SELECT pg_advisory_xact_lock(hashtextextended($1, $2))
	`, "carlina.nextcloud.connector:"+connectorID, nextcloudMutationSeed); err != nil {
		return fmt.Errorf("lock nextcloud connector mutation: %w", err)
	}
	return nil
}

// lockNextcloudConnectorSourceBindings preserves the source publication lock
// order. Preview and cache publication lock the canonical binding before
// connector/grant/credential witnesses; revocation must do the same before it
// changes those witnesses or lets the source-grant trigger update the binding.
// Grant creation holds the shared connector mutation lock before it can add a
// binding, so this ordered set cannot acquire an unobserved concurrent member.
func lockNextcloudConnectorSourceBindings(ctx context.Context, transaction pgx.Tx, connectorIDs ...string) error {
	rows, err := transaction.Query(ctx, `
		SELECT binding.source_binding_id::text
		FROM carlina.source_bindings AS binding
		JOIN carlina.source_grants AS source_grant
		  ON source_grant.source_grant_id = binding.nextcloud_source_grant_id
		 AND source_grant.source_grant_id = binding.source_binding_id
		WHERE source_grant.connector_account_id = ANY($1::uuid[])
		  AND binding.kind = 'nextcloud_dav'
		ORDER BY binding.source_binding_id
		FOR UPDATE OF binding
	`, connectorIDs)
	if err != nil {
		return fmt.Errorf("lock nextcloud connector source bindings: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var bindingID string
		if err := rows.Scan(&bindingID); err != nil {
			return fmt.Errorf("scan nextcloud connector source binding lock: %w", err)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate nextcloud connector source binding locks: %w", err)
	}
	return nil
}

// LoadRetiredNextcloudCredentials returns a bounded cleanup batch. It is an
// internal service operation, not a user-facing authorization surface.
func (repository *Repository) LoadRetiredNextcloudCredentials(ctx context.Context, connectorID string,
	limit int) ([]RetiredConnectorCredential, error) {
	if repository.credentialCipher == nil {
		return nil, fmt.Errorf("Nextcloud credential encryption is not configured")
	}
	if (connectorID != "" && !uuidPattern.MatchString(connectorID)) || limit < 1 || limit > 100 {
		return nil, ErrInvalidInput
	}
	rows, err := repository.pool.Query(ctx, `
		SELECT k.credential_id::text, k.connector_account_id::text, c.server_url, c.login_name,
			k.nonce, k.ciphertext
		FROM carlina.connector_credentials AS k
		JOIN carlina.connector_accounts AS c ON c.connector_account_id = k.connector_account_id
		WHERE c.provider = 'nextcloud' AND k.secret_kind = 'app_password' AND k.state = 'superseded'
		  AND COALESCE(k.next_deletion_at <= clock_timestamp(), TRUE)
		  AND NOT EXISTS(SELECT 1 FROM carlina.nextcloud_mutation_credential_holds h WHERE h.credential_id=k.credential_id AND h.released_at IS NULL)
		  AND ($1 = '' OR k.connector_account_id = NULLIF($1, '')::uuid)
		ORDER BY k.revoked_at, k.credential_id
		LIMIT $2`, connectorID, limit)
	if err != nil {
		return nil, fmt.Errorf("load retired Nextcloud credentials: %w", err)
	}
	defer rows.Close()
	credentials := make([]RetiredConnectorCredential, 0)
	for rows.Next() {
		var credential RetiredConnectorCredential
		var nonce, ciphertext []byte
		if err := rows.Scan(&credential.CredentialID, &credential.ConnectorID, &credential.ServerURL,
			&credential.LoginName, &nonce, &ciphertext); err != nil {
			clearRetiredCredentials(credentials)
			return nil, fmt.Errorf("scan retired Nextcloud credential: %w", err)
		}
		credential.AppPassword, err = repository.credentialCipher.Open(
			nextcloudCredentialPurpose(credential.ConnectorID), nonce, ciphertext)
		wipeSecretBytes(nonce)
		wipeSecretBytes(ciphertext)
		if err != nil {
			clearRetiredCredentials(credentials)
			return nil, fmt.Errorf("decrypt retired Nextcloud credential: %w", err)
		}
		credentials = append(credentials, credential)
	}
	if err := rows.Err(); err != nil {
		clearRetiredCredentials(credentials)
		return nil, fmt.Errorf("iterate retired Nextcloud credentials: %w", err)
	}
	return credentials, nil
}

// HasRetiredNextcloudCredentials says whether Nextcloud still knows old passwords of an
// account, also those that wait for the next attempt to delete them.
func (repository *Repository) HasRetiredNextcloudCredentials(ctx context.Context, connectorID string) (left bool, err error) {
	if !uuidPattern.MatchString(connectorID) {
		return false, ErrInvalidInput
	}
	if err := repository.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT FROM carlina.connector_credentials
			WHERE connector_account_id = $1::uuid AND secret_kind = 'app_password' AND state = 'superseded')`, connectorID).Scan(&left); err != nil {
		return false, fmt.Errorf("look for old Nextcloud passwords: %w", err)
	}
	return left, nil
}

// nextDeletionSQL is when to ask a server again to delete an app password, after
// a number of attempts that failed.
const nextDeletionSQL = `clock_timestamp() + (ARRAY['1 minute', '5 minutes', '15 minutes', '1 hour', '6 hours', '1 day']::interval[])[LEAST(%s, 6)]`

// RecordRetiredNextcloudCredentialFailure lets a password that could not be deleted
// from Nextcloud wait before the next attempt.
func (repository *Repository) RecordRetiredNextcloudCredentialFailure(ctx context.Context, credentialID string) error {
	if !uuidPattern.MatchString(credentialID) {
		return ErrInvalidInput
	}
	if _, err := repository.pool.Exec(ctx, `
		UPDATE carlina.connector_credentials
		SET deletion_attempts = LEAST(deletion_attempts + 1, 1000), next_deletion_at = `+fmt.Sprintf(nextDeletionSQL, "deletion_attempts + 1")+`
		WHERE credential_id = $1::uuid AND state = 'superseded'`, credentialID); err != nil {
		return fmt.Errorf("record that a retired Nextcloud credential was not deleted: %w", err)
	}
	return nil
}

func (repository *Repository) MarkRetiredNextcloudCredentialRevoked(ctx context.Context, credentialID string) error {
	if !uuidPattern.MatchString(credentialID) {
		return ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin retired Nextcloud credential revocation: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	var state string
	err = transaction.QueryRow(ctx, `
		SELECT credential.state
		FROM carlina.connector_credentials AS credential
		JOIN carlina.connector_accounts AS account ON account.connector_account_id=credential.connector_account_id
		WHERE credential.credential_id = $1::uuid AND credential.secret_kind = 'app_password'
		  AND account.provider='nextcloud'
		FOR UPDATE OF credential, account`, credentialID).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrConflict
	}
	if err != nil {
		return fmt.Errorf("lock retired Nextcloud credential: %w", err)
	}
	if state == "revoked" {
		return nil
	}
	if state != "superseded" {
		return ErrConflict
	}
	var held bool
	if err = transaction.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.nextcloud_mutation_credential_holds WHERE credential_id=$1::uuid AND released_at IS NULL)`, credentialID).Scan(&held); err != nil || held {
		return ErrConflict
	}
	result, err := transaction.Exec(ctx, `
		UPDATE carlina.connector_credentials
		SET state = 'revoked', nonce = NULL, ciphertext = NULL, revoked_at = clock_timestamp()
		WHERE credential_id = $1::uuid AND secret_kind = 'app_password' AND state = 'superseded'`, credentialID)
	if err != nil {
		return fmt.Errorf("mark retired Nextcloud credential revoked: %w", err)
	}
	if result.RowsAffected() != 1 {
		return ErrConflict
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit retired Nextcloud credential revocation: %w", err)
	}
	return nil
}

func clearRetiredCredentials(credentials []RetiredConnectorCredential) {
	for credentialIndex := range credentials {
		for byteIndex := range credentials[credentialIndex].AppPassword {
			credentials[credentialIndex].AppPassword[byteIndex] = 0
		}
	}
}

func (repository *Repository) EnqueueNextcloudCredentialCleanup(ctx context.Context, serverURL string, ownNetwork bool,
	loginName string, appPassword []byte, reason string) error {
	if repository.credentialCipher == nil {
		return fmt.Errorf("Nextcloud credential encryption is not configured")
	}
	if err := validateExternalURL(serverURL, 2048); err != nil {
		return err
	}
	if strings.TrimSpace(loginName) != loginName || len(loginName) < 1 || len(loginName) > 512 ||
		!utf8.ValidString(loginName) || strings.ContainsAny(loginName, "\x00\r\n") ||
		len(appPassword) < 16 || len(appPassword) > 4096 || !utf8.Valid(appPassword) || !reasonPattern.MatchString(reason) {
		return ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin Nextcloud credential cleanup enqueue: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.insertNextcloudCredentialCleanup(ctx, transaction, serverURL, ownNetwork, loginName, appPassword, reason); err != nil {
		return err
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit Nextcloud credential cleanup enqueue: %w", err)
	}
	return nil
}

func (repository *Repository) insertNextcloudCredentialCleanup(ctx context.Context, transaction pgx.Tx, serverURL string,
	ownNetwork bool, loginName string, appPassword []byte, reason string) error {
	var cleanupID string
	if err := transaction.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&cleanupID); err != nil {
		return fmt.Errorf("allocate Nextcloud cleanup identity: %w", err)
	}
	nonce, ciphertext, err := repository.credentialCipher.Seal(nextcloudCleanupPurpose(cleanupID), appPassword)
	if err != nil {
		return fmt.Errorf("encrypt Nextcloud cleanup credential: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.nextcloud_credential_cleanups
			(cleanup_id, server_url, own_network, login_name, secret_hash, reason, nonce, ciphertext)
		VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (secret_hash) DO NOTHING`, cleanupID, serverURL, ownNetwork, loginName, hashSecretBytes(appPassword), reason,
		nonce, ciphertext); err != nil {
		return fmt.Errorf("enqueue Nextcloud credential cleanup: %w", err)
	}
	return nil
}

func (repository *Repository) LoadPendingNextcloudCredentialCleanups(ctx context.Context,
	limit int) ([]PendingNextcloudCredentialCleanup, error) {
	if repository.credentialCipher == nil {
		return nil, fmt.Errorf("Nextcloud credential encryption is not configured")
	}
	if limit < 1 || limit > 100 {
		return nil, ErrInvalidInput
	}
	rows, err := repository.pool.Query(ctx, `
		SELECT cleanup_id::text, server_url, own_network, login_name, attempt_count, secret_hash, nonce, ciphertext
		FROM carlina.nextcloud_credential_cleanups
		WHERE state = 'pending' AND next_attempt_at <= clock_timestamp()
		ORDER BY next_attempt_at, cleanup_id
		LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("load pending Nextcloud credential cleanups: %w", err)
	}
	defer rows.Close()
	cleanups := make([]PendingNextcloudCredentialCleanup, 0)
	for rows.Next() {
		var cleanup PendingNextcloudCredentialCleanup
		var expectedHash string
		var nonce, ciphertext []byte
		if err := rows.Scan(&cleanup.CleanupID, &cleanup.ServerURL, &cleanup.OwnNetwork, &cleanup.LoginName,
			&cleanup.AttemptCount, &expectedHash, &nonce, &ciphertext); err != nil {
			clearPendingCleanups(cleanups)
			return nil, fmt.Errorf("scan pending Nextcloud credential cleanup: %w", err)
		}
		cleanup.AppPassword, err = repository.credentialCipher.Open(nextcloudCleanupPurpose(cleanup.CleanupID), nonce, ciphertext)
		wipeSecretBytes(nonce)
		wipeSecretBytes(ciphertext)
		if err != nil || subtle.ConstantTimeCompare([]byte(hashSecretBytes(cleanup.AppPassword)), []byte(expectedHash)) != 1 {
			wipeSecretBytes(cleanup.AppPassword)
			clearPendingCleanups(cleanups)
			return nil, ErrConflict
		}
		cleanups = append(cleanups, cleanup)
	}
	if err := rows.Err(); err != nil {
		clearPendingCleanups(cleanups)
		return nil, fmt.Errorf("iterate pending Nextcloud credential cleanups: %w", err)
	}
	return cleanups, nil
}

func (repository *Repository) MarkNextcloudCredentialCleanupComplete(ctx context.Context, cleanupID string) error {
	if !uuidPattern.MatchString(cleanupID) {
		return ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin Nextcloud credential cleanup completion: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	var state string
	err = transaction.QueryRow(ctx, `
		SELECT state
		FROM carlina.nextcloud_credential_cleanups
		WHERE cleanup_id = $1::uuid
		FOR UPDATE`, cleanupID).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrConflict
	}
	if err != nil {
		return fmt.Errorf("lock Nextcloud credential cleanup: %w", err)
	}
	if state == "deleted" {
		return nil
	}
	if state != "pending" {
		return ErrConflict
	}
	result, err := transaction.Exec(ctx, `
		UPDATE carlina.nextcloud_credential_cleanups
		SET state = 'deleted', nonce = NULL, ciphertext = NULL, completed_at = clock_timestamp(),
			last_attempt_at = clock_timestamp(), last_error_code = NULL
		WHERE cleanup_id = $1::uuid AND state = 'pending'`, cleanupID)
	if err != nil {
		return fmt.Errorf("complete Nextcloud credential cleanup: %w", err)
	}
	if result.RowsAffected() != 1 {
		return ErrConflict
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit Nextcloud credential cleanup completion: %w", err)
	}
	return nil
}

func (repository *Repository) RecordNextcloudCredentialCleanupFailure(ctx context.Context, cleanupID, errorCode string) error {
	if !uuidPattern.MatchString(cleanupID) || !reasonPattern.MatchString(errorCode) {
		return ErrInvalidInput
	}
	result, err := repository.pool.Exec(ctx, `
		UPDATE carlina.nextcloud_credential_cleanups
		SET attempt_count = LEAST(attempt_count + 1, 1000000), last_attempt_at = clock_timestamp(),
			last_error_code = $2,
			next_attempt_at = `+fmt.Sprintf(nextDeletionSQL, "attempt_count + 1")+`
		WHERE cleanup_id = $1::uuid AND state = 'pending'`, cleanupID, errorCode)
	if err != nil {
		return fmt.Errorf("record Nextcloud credential cleanup failure: %w", err)
	}
	if result.RowsAffected() != 1 {
		return ErrConflict
	}
	return nil
}

// AbandonNextcloudCredentialCleanup forgets an app password that could not be
// deleted from its server, unless that is the saved server again.
func (repository *Repository) AbandonNextcloudCredentialCleanup(ctx context.Context, cleanupID string) error {
	if !uuidPattern.MatchString(cleanupID) {
		return ErrInvalidInput
	}
	if _, err := repository.pool.Exec(ctx, `
		DELETE FROM carlina.nextcloud_credential_cleanups
		WHERE cleanup_id = $1::uuid AND state = 'pending'
		  AND server_url IS DISTINCT FROM (SELECT value->>'url' FROM carlina.settings WHERE topic = 'nextcloud')`, cleanupID); err != nil {
		return fmt.Errorf("abandon Nextcloud credential cleanup: %w", err)
	}
	return nil
}

func clearPendingCleanups(cleanups []PendingNextcloudCredentialCleanup) {
	for cleanupIndex := range cleanups {
		wipeSecretBytes(cleanups[cleanupIndex].AppPassword)
	}
}

func scanConnectorAccount(row rowScanner) (ConnectorAccount, error) {
	var account ConnectorAccount
	var capabilityDocument []byte
	err := row.Scan(&account.ID, &account.Provider, &account.ServerURL, &account.ExternalSubject,
		&account.LoginName, &account.DisplayName, &capabilityDocument, &account.State,
		&account.CreatedAt, &account.VerifiedAt, &account.UpdatedAt)
	if err != nil {
		return ConnectorAccount{}, err
	}
	if err := json.Unmarshal(capabilityDocument, &account.Capabilities); err != nil {
		return ConnectorAccount{}, err
	}
	return account, nil
}

func loadUserForSession(ctx context.Context, transaction pgx.Tx, sessionID, userID string, now time.Time) (User, error) {
	row := transaction.QueryRow(ctx, `
		SELECT `+userColumns+`
		FROM carlina.users AS u
		JOIN carlina.sessions AS s ON s.user_id = u.user_id
		WHERE s.session_id = $1::uuid AND u.user_id = $2::uuid
		  AND s.revoked_at IS NULL AND s.auth_revision = u.auth_revision
		  AND s.idle_expires_at > $3 AND s.absolute_expires_at > $3 AND u.state = 'active'
		FOR SHARE OF u, s`, sessionID, userID, now)
	user, err := scanUser(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, ErrUnauthenticated
	}
	if err != nil {
		return User{}, fmt.Errorf("validate connector session: %w", err)
	}
	return user, nil
}

func loadActiveUser(ctx context.Context, transaction pgx.Tx, userID string) (User, error) {
	row := transaction.QueryRow(ctx, `
		SELECT `+userColumns+`
		FROM carlina.users AS u WHERE u.user_id = $1::uuid AND u.state = 'active' FOR SHARE`, userID)
	user, err := scanUser(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, ErrUnauthenticated
	}
	if err != nil {
		return User{}, fmt.Errorf("load linked user: %w", err)
	}
	return user, nil
}

func validateNextcloudAccountInput(input NextcloudAccountInput, appPassword []byte) error {
	if err := validateExternalURL(input.ServerURL, 2048); err != nil {
		return err
	}
	for _, field := range []string{input.UserID, input.LoginName} {
		if strings.TrimSpace(field) != field || len(field) < 1 || len(field) > 512 || !utf8.ValidString(field) ||
			strings.ContainsAny(field, "\x00\r\n") {
			return fmt.Errorf("%w: invalid Nextcloud account identity", ErrInvalidInput)
		}
	}
	if len(appPassword) < 16 || len(appPassword) > 4096 || !utf8.Valid(appPassword) {
		return fmt.Errorf("%w: invalid Nextcloud app password", ErrInvalidInput)
	}
	return nil
}

func validateExternalURL(value string, maximum int) error {
	if strings.TrimSpace(value) != value || len(value) < 8 || len(value) > maximum ||
		(!strings.HasPrefix(value, "https://") && !strings.HasPrefix(value, "http://")) || !utf8.ValidString(value) {
		return fmt.Errorf("%w: invalid external service URL", ErrInvalidInput)
	}
	return nil
}

func normalizeExternalProfile(displayName, email string) (string, string) {
	displayName = strings.TrimSpace(displayName)
	if len(displayName) > 200 || !utf8.ValidString(displayName) {
		displayName = ""
	}
	email = strings.ToLower(strings.TrimSpace(email))
	if len(email) > 320 || !utf8.ValidString(email) || strings.Count(email, "@") != 1 || strings.ContainsAny(email, " \t\r\n") {
		email = ""
	}
	return displayName, email
}

// The purposes below are empty for an ID that is not valid. The cipher refuses
// an empty purpose.

func nextcloudFlowPurpose(flowID string) string {
	purpose, _ := credentialpurpose.NextcloudFlow(flowID)
	return purpose
}

func nextcloudCredentialPurpose(connectorID string) string {
	purpose, _ := credentialpurpose.NextcloudConnector(connectorID)
	return purpose
}

func nextcloudCleanupPurpose(cleanupID string) string {
	purpose, _ := credentialpurpose.NextcloudCleanup(cleanupID)
	return purpose
}

func isNextcloudDuplicate(err error) bool {
	var postgresError *pgconn.PgError
	return errors.As(err, &postgresError) && postgresError.Code == "23505"
}
