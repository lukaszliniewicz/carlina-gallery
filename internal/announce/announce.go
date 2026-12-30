// Package announce tells others what the gallery has changed on the disk: Nextcloud, for a
// folder that it shows as well, and an address that an administrator has chosen. Nothing
// waits for that, and nothing is undone if it does not work.
package announce

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
)

const (
	// Changes wait until no other one has come for a moment. Nextcloud compares times in
	// full seconds, so it can miss a change right after a look.
	quiet = 3 * time.Second
	// longestWait is for somebody who changes one file after another.
	longestWait = 30 * time.Second
	// The pause after a failure begins with firstPause and doubles each time.
	firstPause   = 10 * time.Second
	longestPause = time.Hour
	// giveUpAfter is how old a change can get.
	giveUpAfter = 24 * time.Hour
	// maximumChanges is how many of them are told at once.
	maximumChanges = 100

	lockSeed int64 = 0x4361726c54656c6c
)

// Change is a file or folder that the gallery has moved, made or deleted. Paths begin at
// the top of the folder that the operator offers. From is empty if it is new, and To if it
// is gone for good.
type Change struct {
	From, To string
	IsFolder bool
}

// Write notes changes for everybody who wants to hear of them. It belongs into the
// transaction that records the changes, so that nothing is forgotten.
func Write(ctx context.Context, tx pgx.Tx, sourceID string, changes ...Change) error {
	var from, to []string
	var folders []bool
	for _, change := range changes {
		from, to, folders = append(from, change.From), append(to, change.To), append(folders, change.IsFolder)
	}
	// Several libraries can have the same folder, and only one of them is connected.
	if _, err := tx.Exec(ctx, `
		INSERT INTO carlina.unheard_changes (listener_id, source_binding_id, root_reference, from_path, to_path, is_folder)
		SELECT listener.listener_id, changed.source_binding_id, changed.root_reference,
			NULLIF(change.from_path, ''), NULLIF(change.to_path, ''), change.is_folder
		FROM carlina.source_bindings AS changed
		CROSS JOIN unnest($2::text[], $3::text[], $4::boolean[]) WITH ORDINALITY AS change (from_path, to_path, is_folder, number)
		CROSS JOIN carlina.change_listeners AS listener
		LEFT JOIN carlina.source_bindings AS shown ON shown.source_binding_id = listener.source_binding_id
		WHERE changed.source_binding_id = $1::uuid AND changed.kind = 'local_readonly'
		  AND changed.state = 'active' AND changed.may_change
		  AND (listener.source_binding_id IS NULL OR (
			shown.source_binding_id IS NOT NULL AND shown.kind = 'local_readonly'
			AND shown.state = 'active' AND shown.may_change
			AND shown.root_reference = changed.root_reference
			AND (COALESCE(change.from_path, '') = shown.local_root_path
				OR starts_with(COALESCE(change.from_path, ''), rtrim(shown.local_root_path, '/') || '/')
				OR COALESCE(change.to_path, '') = shown.local_root_path
				OR starts_with(COALESCE(change.to_path, ''), rtrim(shown.local_root_path, '/') || '/'))
		  ))
		ORDER BY change.number, listener.listener_id`, sourceID, from, to, folders); err != nil {
		return fmt.Errorf("note what others are to hear: %w", err)
	}
	return nil
}

// Told says how it went. Problem is empty if it worked the last time.
type Told struct {
	WorkedAt *time.Time `json:"worked_at,omitempty"`
	Problem  string     `json:"problem,omitempty"`
}

// Why somebody could not be told.
const (
	Unreachable = "unreachable" // nothing answers

	// Nextcloud.
	PasswordRefused = "password_refused" // it wants another app password, or the account is not connected any more
	SwitchedOff     = "off"              // the administrator has switched Nextcloud off
	FolderMissing   = "folder_missing"   // the folder is not in the account
	NotPermitted    = "not_permitted"    // the account may not read the folder
	// Nextcloud still lists a name that has gone on the disk. The change counts as
	// told, because asking again does not help. The next look clears it.
	OldNamesStay = "old_names_stay"

	// The address.
	Certificate  = "certificate"   // it has no valid certificate
	NotEncrypted = "not_encrypted" // http:// is only for the own network
	Redirected   = "redirected"    // it sends the gallery somewhere else
	Refused      = "refused"       // it answers with an error
)

// Problem is an error with such a reason.
type Problem struct {
	Reason string
	Cause  error
}

func (problem *Problem) Error() string {
	if problem.Cause == nil {
		return problem.Reason
	}
	return problem.Reason + ": " + observability.Cause(problem.Cause)
}
func (problem *Problem) Unwrap() error { return problem.Cause }

// NextcloudFolder is a folder on this server that Nextcloud shows as well.
type NextcloudFolder struct {
	AccountID string
	// Path is what the folder is called in the account, and LocalPath what it is called
	// in changes.
	Path, LocalPath string
}

// Nextcloud makes it look at the places of changes. Package source implements it.
type Nextcloud interface {
	LookAtChanges(ctx context.Context, folder NextcloudFolder, changes []Change) error
}

// Teller tells everybody what they have not heard yet.
type Teller struct {
	pool      *pgxpool.Pool
	hook      *Hook
	nextcloud Nextcloud
}

func NewTeller(pool *pgxpool.Pool, cipher *identity.CredentialCipher, nextcloud Nextcloud, folderName func(rootID string) string) *Teller {
	return &Teller{pool: pool, hook: NewHook(pool, cipher, folderName), nextcloud: nextcloud}
}

// Run goes on until the context ends, or until there is nothing to tell if once is set.
func (teller *Teller) Run(ctx context.Context, poll time.Duration, once bool, errorOutput io.Writer) error {
	for {
		listeners, err := teller.due(ctx)
		toldAny := false
		for _, listenerID := range listeners {
			problem, told, failure := teller.tell(ctx, listenerID)
			toldAny = toldAny || told
			if err = errors.Join(err, failure); problem != nil && ctx.Err() == nil {
				if refused, known := errors.AsType[*Problem](problem); !known || refused.Reason != OldNamesStay {
					fmt.Fprintf(errorOutput, "telling others of changes failed: %s\n", observability.Cause(problem)) //nolint:errcheck
				}
			}
		}
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		if once && len(listeners) == 0 {
			return nil
		}
		if toldAny {
			continue // There can be more.
		}
		select {
		case <-time.After(poll):
		case <-ctx.Done():
		}
	}
}

// due finds out whom to tell something now, and gives up what is too old. While the
// account of a person is switched off, Nextcloud hears nothing through them.
func (teller *Teller) due(ctx context.Context) ([]string, error) {
	if _, err := teller.pool.Exec(ctx, `
		DELETE FROM carlina.unheard_changes WHERE changed_at < clock_timestamp() - $1::interval`, giveUpAfter); err != nil {
		return nil, fmt.Errorf("give up what nobody has heard: %w", err)
	}
	rows, _ := teller.pool.Query(ctx, `
		SELECT listener.listener_id::text
		FROM carlina.change_listeners AS listener
		CROSS JOIN LATERAL (
			SELECT min(changed_at) AS first, max(changed_at) AS last FROM carlina.unheard_changes WHERE listener_id = listener.listener_id
		) AS unheard
		LEFT JOIN carlina.connector_accounts AS account USING (connector_account_id)
		LEFT JOIN carlina.users AS person ON person.user_id = account.user_id
		LEFT JOIN carlina.source_bindings AS shown ON shown.source_binding_id = listener.source_binding_id
		WHERE listener.next_try_at <= clock_timestamp() AND person.state IS DISTINCT FROM 'disabled'
		  AND (listener.source_binding_id IS NULL OR (shown.source_binding_id IS NOT NULL
			AND shown.kind = 'local_readonly' AND shown.state = 'active' AND shown.may_change))
		  AND (listener.connector_account_id IS NULL OR account.state = 'active')
		  AND (unheard.last < clock_timestamp() - $1::interval OR unheard.first < clock_timestamp() - $2::interval)
		ORDER BY listener.next_try_at`, quiet, longestWait)
	listeners, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("find out whom to tell of changes: %w", err)
	}
	return listeners, nil
}

// tell tells one of them, unless another process is at it. The problem is why that did not
// work, told says whether anything was really told, and err is one of the gallery itself.
func (teller *Teller) tell(ctx context.Context, listenerID string) (problem error, told bool, err error) {
	connection, err := teller.pool.Acquire(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("connect to tell others: %w", err)
	}
	defer connection.Release()
	var alone bool
	if err := connection.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended($1, $2))`, listenerID, lockSeed).Scan(&alone); err != nil {
		return nil, false, fmt.Errorf("lock whom to tell: %w", err)
	}
	if !alone {
		return nil, false, nil
	}
	defer func() {
		unlock, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, err := connection.Exec(unlock, `SELECT pg_advisory_unlock(hashtextextended($1, $2))`, listenerID, lockSeed); err != nil {
			_ = connection.Conn().Close(unlock)
		}
	}()

	to := listener{ID: listenerID}
	err = connection.QueryRow(ctx, `
		SELECT COALESCE(listener.connector_account_id::text, ''), COALESCE(listener.nextcloud_path, ''), COALESCE(source.local_root_path, ''),
			COALESCE(setting.value->>'address', ''), listener.secret_nonce, listener.secret_ciphertext
		FROM carlina.change_listeners AS listener
		LEFT JOIN carlina.settings AS setting ON listener.source_binding_id IS NULL AND setting.topic = $2
		LEFT JOIN carlina.source_bindings AS source USING (source_binding_id)
		LEFT JOIN carlina.connector_accounts AS account USING (connector_account_id)
		LEFT JOIN carlina.users AS person ON person.user_id = account.user_id
		WHERE listener.listener_id = $1::uuid AND listener.next_try_at <= clock_timestamp()
		  AND (listener.connector_account_id IS NULL OR account.state = 'active')
		  AND person.state IS DISTINCT FROM 'disabled'
		  AND (listener.source_binding_id IS NULL OR (source.source_binding_id IS NOT NULL
			AND source.kind = 'local_readonly' AND source.state = 'active' AND source.may_change))`,
		listenerID, topic).Scan(&to.Folder.AccountID, &to.Folder.Path, &to.Folder.LocalPath, &to.Address, &to.Nonce, &to.Ciphertext)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil // Somebody has ended it, or another process has just tried in vain.
	}
	if err != nil {
		return nil, false, fmt.Errorf("read whom to tell: %w", err)
	}
	unheard, err := readUnheard(ctx, connection, listenerID)
	if err != nil || len(unheard) == 0 {
		return nil, false, err
	}
	if to.Folder.AccountID == "" {
		problem = teller.hook.send(ctx, to, unheard)
	} else {
		changes := make([]Change, 0, len(unheard))
		for _, change := range unheard {
			changes = append(changes, change.Change)
		}
		problem = teller.nextcloud.LookAtChanges(ctx, to.Folder, changes)
	}
	if ctx.Err() != nil {
		return nil, false, nil
	}
	if _, known := errors.AsType[*Problem](problem); problem != nil && !known {
		return nil, false, problem
	}
	if err := record(ctx, connection, to, problem, unheard); err != nil {
		return nil, false, err
	}
	return problem, true, nil
}

// listener is somebody whom the gallery tells, with the folder in Nextcloud, or the address
// and its secret, that were chosen when it began.
type listener struct {
	ID                string
	Folder            NextcloudFolder
	Address           string
	Nonce, Ciphertext []byte
}

type unheardChange struct {
	ID     int64
	RootID string
	Change
	ChangedAt time.Time
}

func readUnheard(ctx context.Context, connection *pgxpool.Conn, listenerID string) ([]unheardChange, error) {
	rows, _ := connection.Query(ctx, `
		SELECT change_id, root_reference, COALESCE(from_path, ''), COALESCE(to_path, ''), is_folder, changed_at
		FROM carlina.unheard_changes WHERE listener_id = $1::uuid ORDER BY change_id LIMIT $2`, listenerID, maximumChanges)
	var changes []unheardChange
	var change unheardChange
	if _, err := pgx.ForEachRow(rows, []any{&change.ID, &change.RootID, &change.From, &change.To, &change.IsFolder, &change.ChangedAt}, func() error {
		changes = append(changes, change)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read what is to be told: %w", err)
	}
	return changes, nil
}

// record writes down how it went. Changes that were not told stay for the next time. It
// locks who hears of them before the changes, like whoever ends it. If somebody has chosen
// another folder or address meanwhile, that one has not heard of anything yet, and how it
// went says nothing about it.
func record(ctx context.Context, database interface {
	Begin(context.Context) (pgx.Tx, error)
}, to listener, problem error, told []unheardChange) error {
	const theSame = `listener_id = $1::uuid AND connector_account_id IS NOT DISTINCT FROM NULLIF($2, '')::uuid
		AND nextcloud_path IS NOT DISTINCT FROM NULLIF($3, '') AND secret_nonce IS NOT DISTINCT FROM $4`
	var reason *string
	if refused, failed := errors.AsType[*Problem](problem); failed {
		reason = &refused.Reason
	}
	if err := pgx.BeginFunc(ctx, database, func(tx pgx.Tx) error {
		if reason != nil && *reason != OldNamesStay {
			_, err := tx.Exec(ctx, `
				UPDATE carlina.change_listeners
				SET problem = $5, failures = failures + 1,
					next_try_at = clock_timestamp() + LEAST($7::interval, $6::interval * power(2, LEAST(failures, 20)))
				WHERE `+theSame, to.ID, to.Folder.AccountID, to.Folder.Path, to.Nonce, reason, firstPause, longestPause)
			return err
		}
		command, err := tx.Exec(ctx, `
			UPDATE carlina.change_listeners
			SET worked_at = clock_timestamp(), problem = $5, failures = 0, next_try_at = clock_timestamp()
			WHERE `+theSame, to.ID, to.Folder.AccountID, to.Folder.Path, to.Nonce, reason)
		if err != nil || command.RowsAffected() == 0 {
			return err
		}
		ids := make([]int64, 0, len(told))
		for _, change := range told {
			ids = append(ids, change.ID)
		}
		_, err = tx.Exec(ctx, `DELETE FROM carlina.unheard_changes WHERE change_id = ANY($1)`, ids)
		return err
	}); err != nil {
		return fmt.Errorf("record whether others have heard: %w", err)
	}
	return nil
}
