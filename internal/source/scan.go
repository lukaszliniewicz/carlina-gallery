package source

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photos"
)

const (
	// maximumScans is how many sources are looked through side by side. Each scan
	// has a database connection of its own.
	maximumScans = 6
	// fullCheckEvery is how often a scan lists every folder in Nextcloud, because
	// not all storage behind it reports changes.
	fullCheckEvery = 7 * 24 * time.Hour
	// trashCheckEvery is how often a scan finds out which deleted files are still in
	// the trash, because that can be a very long list.
	trashCheckEvery = 24 * time.Hour
	// progressEvery is how often a scan says how many folders are left.
	progressEvery = 2 * time.Second
	// scanRetry is how long a source waits after an error of the gallery itself.
	scanRetry = time.Minute
	// While something happens, the photos are counted every two seconds, or less
	// often if that would take more than a twentieth of the time. Otherwise once a
	// minute is enough.
	countOften  = 2 * time.Second
	countShare  = 20
	countAtRest = time.Minute

	scanLockSeed int64 = 0x4361726c5363616e
)

// scanWrites is how many files or folders one transaction of a scan changes at
// most. A test makes it smaller.
var scanWrites = 1000

// errScannedElsewhere means that another process looks through a source.
var errScannedElsewhere = errors.New("another process is at it")

// errScanOver ends a scan whose source was disconnected or changed meanwhile.
// Whatever is still true about it is found out by the next one.
var errScanOver = errors.New("the source has changed during the scan")

// scan looks through one source. The database knows every folder and file; a
// scan compares one folder after another with the source and writes only the
// differences. It can end after any transaction, and the next one goes on.
type scan struct {
	coordinator *Coordinator
	sourceID    string
	// connection holds the lock of the source, and everything is written through
	// it. If it breaks, the lock is free and this scan cannot write any more.
	connection *pgxpool.Conn
	interval   time.Duration
	// lookout is nil if no other scan follows by itself.
	lookout *lookout
	began   time.Time
	writing time.Duration
	copying bool // somebody else, at the moment

	libraryID           string
	source              sourceAccess
	startedAt           time.Time
	compareWholeSeconds bool
	// lastEnd is when the last scan ended that went through the whole source. Only
	// what was missing by then can be gone.
	lastEnd time.Time
	tree    tree
	binding nextcloudBinding

	policyID  string
	selection *CompiledSelection

	// waiting has the folders of a source on this server that are left. For
	// Nextcloud the database knows them.
	waiting      []scanFolder
	lastProgress time.Time
	// again: another scan is wanted at once, because something was missing for the
	// first time, or a file may have replaced another one.
	again bool
}

// RunScans looks through all sources, each of them at the interval that the
// administrator chose or when something asks for it, and keeps the numbers of
// their photos up to date. It goes on until the context ends, or until no source
// is due if once is set.
func (coordinator *Coordinator) RunScans(ctx context.Context, poll time.Duration, once bool, errorOutput io.Writer) error {
	type result struct {
		sourceID string
		lookout  *lookout
		err      error
	}
	results := make(chan result)
	running := make(map[string]bool)
	news, lookouts := make(chan struct{}, 1), make(lookouts)
	retry := make(map[string]time.Time)
	limit := min(maximumScans, max(1, int(coordinator.repository.pool.Config().MaxConns)/2))
	var counted time.Time
	var pause time.Duration
	var changing bool
	var chosen map[string]string
	defer func() {
		for range running {
			(<-results).lookout.close()
		}
		for _, lookout := range lookouts {
			lookout.close()
		}
	}()
	for {
		changed, rest := lookouts.changed(running)
		if err := coordinator.askForScans(ctx, changed); err != nil && ctx.Err() == nil {
			return err
		}
		var scanned []string
		if !once {
			scanned = slices.AppendSeq([]string{}, maps.Keys(lookouts))
		}
		interval, due, err := coordinator.scansDue(ctx, scanned)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		for _, sourceID := range due {
			if len(running) >= limit {
				break
			}
			if running[sourceID] || time.Now().Before(retry[sourceID]) {
				continue
			}
			running[sourceID] = true
			looking := lookouts[sourceID]
			if looking == nil && !once {
				looking = &lookout{news: news}
			}
			if looking != nil {
				looking.changed.Store(false)
			}
			go func() { results <- result{sourceID, looking, coordinator.scanSource(ctx, sourceID, interval, looking)} }()
		}
		if once && len(running) == 0 {
			return nil
		}
		// Somebody who leaves out a folder wants to see that it has worked.
		choices, err := coordinator.choices(ctx)
		if err != nil && ctx.Err() == nil {
			return err
		}
		if !maps.Equal(choices, chosen) {
			lookouts.follow(chosen, choices, running)
			chosen, changing = choices, true
		}
		if since := time.Since(counted); since > countAtRest || (since > pause && (changing || len(running) > 0)) {
			started := time.Now()
			changing, err = coordinator.countPhotos(ctx)
			counted = time.Now()
			pause = max(countOften, countShare*counted.Sub(started))
			if err != nil && ctx.Err() == nil {
				// Nothing depends on the numbers, so everything else goes on.
				fmt.Fprintf(errorOutput, "counting photos failed: %v\n", err) //nolint:errcheck
				pause = countAtRest
			}
		}
		select {
		case finished := <-results:
			changing = true
			delete(running, finished.sourceID)
			delete(retry, finished.sourceID)
			if _, exists := chosen[finished.sourceID]; !exists {
				finished.lookout.close()
			} else if finished.lookout != nil && !errors.Is(finished.err, errScannedElsewhere) {
				lookouts[finished.sourceID] = finished.lookout
			}
			if finished.err != nil {
				retry[finished.sourceID] = time.Now().Add(scanRetry)
			}
			if finished.err != nil && !errors.Is(finished.err, errScannedElsewhere) {
				fmt.Fprintf(errorOutput, "a scan failed: %s\n", observability.Cause(finished.err)) //nolint:errcheck
			}
		case <-news:
		case <-time.After(min(poll, rest)):
		case <-ctx.Done():
		}
	}
}

// choices gives the rules of each source. They change when somebody chooses other
// folders, and also when it is the same choice again after another one.
func (coordinator *Coordinator) choices(ctx context.Context) (map[string]string, error) {
	rows, _ := coordinator.repository.pool.Query(ctx, `
		SELECT source_binding_id::text, concat(active_policy_id, ' ', selection_generation) FROM carlina.source_bindings WHERE state = 'active'`)
	choices := make(map[string]string)
	var sourceID, choice string
	if _, err := pgx.ForEachRow(rows, []any{&sourceID, &choice}, func() error {
		choices[sourceID] = choice
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read which folders are chosen: %w", err)
	}
	return choices, nil
}

// scansDue lists the sources to scan now. A process that goes on looking says which ones it
// has scanned. It begins with all other folders on this server, because something can have
// changed there while nobody was looking.
func (coordinator *Coordinator) scansDue(ctx context.Context, scanned []string) (time.Duration, []string, error) {
	limits, err := coordinator.limits(ctx)
	if err != nil {
		return 0, nil, fmt.Errorf("read how often to scan: %w", err)
	}
	// A shorter interval also applies to scans that were planned before. A source
	// that waited for a password or for a setting is due when it has it. One in which
	// files are moving waits for that, and a move without an end needs a scan.
	rows, err := coordinator.repository.pool.Query(ctx, `
		SELECT source.source_binding_id::text FROM carlina.source_bindings AS source
		CROSS JOIN LATERAL (
			SELECT bool_or(move.until >= clock_timestamp()) AS moving, bool_or(move.until < clock_timestamp() AND `+settledHereSQL+`) AS stopped
			FROM carlina.file_moves AS move
			WHERE move.done_at IS NULL AND move.source_binding_id IN (SELECT carlina.same_files(source.source_binding_id))
		) AS open
		WHERE `+ownedSource+` AND open.moving IS NOT TRUE AND (source.next_scan_at <= clock_timestamp()
			OR (source.unavailable_since IS NULL AND source.scan_finished_at < clock_timestamp() - $1::interval)
			OR (source.unavailable_since IS NULL AND open.stopped)
			OR (source.kind = 'local_readonly' AND source.source_binding_id <> ALL($2::uuid[]))
			OR (source.unavailable_reason IN ('`+unavailablePassword+`', '`+unavailableOff+`') AND `+nextcloudsettings.ConnectedSourceSQL+`))
		ORDER BY source.next_scan_at, source.source_binding_id`, limits.RescanInterval(), scanned)
	if err != nil {
		return 0, nil, fmt.Errorf("find sources to scan: %w", err)
	}
	due, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, nil, fmt.Errorf("find sources to scan: %w", err)
	}
	return limits.RescanInterval(), due, nil
}

// scanSource does one scan, unless another process is at it.
func (coordinator *Coordinator) scanSource(ctx context.Context, sourceID string, interval time.Duration, lookout *lookout) error {
	connection, err := coordinator.repository.pool.Acquire(ctx)
	if err != nil {
		return ignoreEnd(ctx, fmt.Errorf("connect for a scan: %w", err))
	}
	defer connection.Release()
	var alone bool
	if err := connection.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended($1, $2))`, sourceID, scanLockSeed).Scan(&alone); err != nil {
		return ignoreEnd(ctx, fmt.Errorf("lock a source for a scan: %w", err))
	}
	if !alone {
		return errScannedElsewhere
	}
	defer func() {
		unlock, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, err := connection.Exec(unlock, `SELECT pg_advisory_unlock(hashtextextended($1, $2))`, sourceID, scanLockSeed); err != nil {
			_ = connection.Conn().Close(unlock)
		}
	}()
	scan := &scan{coordinator: coordinator, sourceID: sourceID, connection: connection, interval: interval, lookout: lookout, began: time.Now()}
	err = scan.run(ctx)
	if lookout != nil {
		lookout.restsUntil = time.Now().Add(scan.rest())
	}
	if scan.tree != nil {
		scan.tree.Close()
	}
	return ignoreEnd(ctx, err)
}

// ignoreEnd drops the error of something that ended because the worker stops.
func ignoreEnd(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return nil
	}
	return err
}

func (scan *scan) run(ctx context.Context) error {
	err := scan.begin(ctx)
	if err == nil {
		err = scan.walk(ctx)
	}
	if err == nil {
		err = scan.checkTrash(ctx)
	}
	if err == nil {
		err = scan.finish(ctx)
	}
	var problem *unavailable
	if ctx.Err() == nil && errors.As(err, &problem) {
		err = scan.giveUp(ctx, problem)
	}
	if errors.Is(err, errScanOver) || errors.Is(err, nextcloudsettings.ErrChanged) || errors.Is(err, nextcloudsettings.ErrSwitchedOff) {
		return nil
	}
	return err
}

func (scan *scan) begin(ctx context.Context) error {
	return pgx.BeginFunc(ctx, scan.connection, func(tx pgx.Tx) error {
		if err := lockSource(ctx, tx, scan.sourceID); err != nil {
			return err
		}
		var problem string
		var fullCheck bool
		err := tx.QueryRow(ctx, `
			SELECT source.library_id::text,
				source.kind = 'nextcloud_dav' AND COALESCE(source.full_check_at < clock_timestamp() - $2::interval, TRUE),
				CASE WHEN `+nextcloudsettings.ConnectedSourceSQL+` THEN '' WHEN COALESCE(`+nextcloudsettings.SavedAddressSQL+`, '') = '' THEN '`+unavailableOff+`'
					ELSE '`+unavailablePassword+`' END,
				`+sourceAccessColumns+`, source.compare_in_whole_seconds
			FROM carlina.source_bindings AS source`+sourceAccessJoins+`
			WHERE source.source_binding_id = $1::uuid AND `+ownedSource, scan.sourceID, fullCheckEvery).Scan(
			append([]any{&scan.libraryID, &fullCheck, &problem}, append(scan.source.columns(), &scan.compareWholeSeconds)...)...)
		if errors.Is(err, pgx.ErrNoRows) {
			return errScanOver
		}
		if err != nil {
			return fmt.Errorf("read a source: %w", err)
		}
		if problem != "" {
			return &unavailable{reason: problem}
		}
		if fullCheck {
			if _, err := tx.Exec(ctx, `
				UPDATE carlina.source_folders SET listed_etag = NULL
				WHERE source_binding_id = $1::uuid AND listed_etag IS NOT NULL`, scan.sourceID); err != nil {
				return fmt.Errorf("plan a full check: %w", err)
			}
		}
		if err := tx.QueryRow(ctx, `
			UPDATE carlina.source_bindings
			SET scan_started_at = clock_timestamp(), folders_left = COALESCE(folders_left, 0),
				full_check_at = CASE WHEN $2 OR full_check_at IS NULL THEN clock_timestamp() ELSE full_check_at END
			WHERE source_binding_id = $1::uuid RETURNING scan_started_at, COALESCE(scan_finished_at, 'epoch')`,
			scan.sourceID, fullCheck).Scan(&scan.startedAt, &scan.lastEnd); err != nil {
			return fmt.Errorf("begin a scan: %w", err)
		}
		return nil
	})
}

// walk compares every folder that may have changed.
func (scan *scan) walk(ctx context.Context) error {
	var err error
	if scan.tree, scan.binding, err = scan.coordinator.openTree(ctx, scan.source); err != nil {
		return err
	}
	root, err := scan.coordinator.reach(ctx, scan.connection, scan.sourceID, scan.source, scan.tree)
	if err != nil {
		return err
	}
	if err := scan.coordinator.settleMoves(ctx, scan.sourceID, scan.source.Kind, scan.source.AuthorityRevision); err != nil {
		return err
	}
	if err := scan.enter(ctx, root); err != nil {
		return err
	}
	if local, ok := scan.tree.(*localTree); ok && scan.lookout != nil {
		scan.lookout.begin(local.folder)
	}
	var heldBack []scanFolder
	looked := make(map[string]bool)
	for {
		if err := scan.progress(ctx); err != nil {
			return err
		}
		folder, found, err := scan.next(ctx)
		if err != nil {
			return err
		}
		last := false
		if !found {
			// Now that everything else has been looked at, it is clearer whether a file
			// or folder was replaced by another one or has only moved.
			if len(heldBack) == 0 {
				scan.lookout.end()
				return nil
			}
			folder, heldBack, last = heldBack[0], heldBack[1:], true
		}
		held, err := scan.compare(ctx, folder, last)
		if err != nil {
			return err
		}
		if held && !looked[folder.ID] {
			looked[folder.ID] = true
			heldBack = append(heldBack, folder)
		}
	}
}

// enter records the chosen folder, which is there.
func (scan *scan) enter(ctx context.Context, root found) error {
	scan.source.RootIdentity = root.ExternalID
	return scan.write(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			UPDATE carlina.source_bindings SET unavailable_since = NULL, unavailable_reason = NULL
			WHERE source_binding_id = $1::uuid AND unavailable_since IS NOT NULL`, scan.sourceID); err != nil {
			return fmt.Errorf("record that a source is available: %w", err)
		}
		// A folder below the chosen one can have taken its place.
		if _, err := tx.Exec(ctx, `
			DELETE FROM carlina.source_folders
			WHERE source_binding_id = $1::uuid AND external_id = $2 AND parent_id IS NOT NULL`, scan.sourceID, root.ExternalID); err != nil {
			return fmt.Errorf("forget a folder: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO carlina.source_folders AS folder (source_binding_id, external_id, path, etag, external_storage)
			VALUES ($1::uuid, $2, $3, $4, $5)
			ON CONFLICT (source_binding_id) WHERE parent_id IS NULL DO UPDATE
			SET external_id = EXCLUDED.external_id, etag = EXCLUDED.etag, external_storage = EXCLUDED.external_storage
			WHERE (folder.external_id, folder.etag, folder.external_storage)
				IS DISTINCT FROM (EXCLUDED.external_id, EXCLUDED.etag, EXCLUDED.external_storage)`,
			scan.sourceID, root.ExternalID, root.Path, root.ETag, root.External); err != nil {
			return fmt.Errorf("record the chosen folder: %w", err)
		}
		if scan.source.Kind != "local_readonly" {
			return nil
		}
		folder := scanFolder{Path: root.Path}
		if err := tx.QueryRow(ctx, `
			SELECT folder_id::text FROM carlina.source_folders
			WHERE source_binding_id = $1::uuid AND parent_id IS NULL`, scan.sourceID).Scan(&folder.ID); err != nil {
			return fmt.Errorf("read the chosen folder: %w", err)
		}
		scan.waiting = []scanFolder{folder}
		return nil
	})
}

// foldersToList are those that Nextcloud reported with another ETag than the one
// at which they were last compared, and that this scan has not yet tried.
const foldersToList = `FROM carlina.source_folders AS folder
	LEFT JOIN carlina.source_folders AS parent ON parent.folder_id = folder.parent_id
	WHERE folder.source_binding_id = $1::uuid AND folder.listed_etag IS DISTINCT FROM folder.etag
	  AND folder.absent_since IS NULL AND NOT folder.in_trash AND (folder.tried_at IS NULL OR folder.tried_at < $2)`

func (scan *scan) next(ctx context.Context) (folder scanFolder, exists bool, err error) {
	if scan.source.Kind == "local_readonly" {
		if len(scan.waiting) == 0 {
			return scanFolder{}, false, nil
		}
		last := len(scan.waiting) - 1
		folder, scan.waiting = scan.waiting[last], scan.waiting[:last]
		return folder, true, nil
	}
	err = scan.connection.QueryRow(ctx, `
		SELECT folder.folder_id::text, folder.path, folder.external_id, folder.external_storage,
			folder.external_storage AND NOT COALESCE(parent.external_storage, FALSE)
		`+foldersToList+` ORDER BY folder.path LIMIT 1`, scan.sourceID, scan.startedAt).Scan(
		&folder.ID, &folder.Path, &folder.ExternalID, &folder.External, &folder.Mount)
	if errors.Is(err, pgx.ErrNoRows) {
		return scanFolder{}, false, nil
	}
	if err != nil {
		return scanFolder{}, false, fmt.Errorf("find the next folder: %w", err)
	}
	return folder, true, nil
}

func (scan *scan) progress(ctx context.Context) error {
	if time.Since(scan.lastProgress) < progressEvery {
		return nil
	}
	left := len(scan.waiting)
	if scan.source.Kind != "local_readonly" {
		if err := scan.connection.QueryRow(ctx, `SELECT count(*) `+foldersToList, scan.sourceID, scan.startedAt).Scan(&left); err != nil {
			return fmt.Errorf("count the folders that are left: %w", err)
		}
	}
	if _, err := scan.connection.Exec(ctx, `
		UPDATE carlina.source_bindings SET folders_left = $2
		WHERE source_binding_id = $1::uuid AND authority_revision = $3 AND folders_left <> $2`,
		scan.sourceID, left, scan.source.AuthorityRevision); err != nil {
		return fmt.Errorf("record the folders that are left: %w", err)
	}
	scan.lastProgress = time.Now()
	return nil
}

// write changes something about the source while it still belongs to it: the
// Nextcloud server is the one that was asked, and its owner may add photos.
func (scan *scan) write(ctx context.Context, change func(pgx.Tx) error) error {
	defer func(began time.Time) { scan.writing += time.Since(began) }(time.Now())
	return pgx.BeginFunc(ctx, scan.connection, func(tx pgx.Tx) error {
		if scan.binding != nil {
			if err := publish(ctx, tx, scan.binding); err != nil {
				return err
			}
		}
		if err := lockSource(ctx, tx, scan.sourceID); err != nil {
			return err
		}
		var policyID string
		var authority int64
		err := tx.QueryRow(ctx, `
			SELECT source.active_policy_id::text, source.authority_revision FROM carlina.source_bindings AS source
			WHERE source.source_binding_id = $1::uuid AND `+readableSource, scan.sourceID).Scan(&policyID, &authority)
		if errors.Is(err, pgx.ErrNoRows) {
			return errScanOver
		}
		if err != nil {
			return fmt.Errorf("check a source: %w", err)
		}
		if authority != scan.source.AuthorityRevision {
			return errScanOver
		}
		if policyID != scan.policyID {
			policy, err := loadSelectionPolicy(ctx, tx, scan.sourceID, policyID)
			if err != nil {
				return err
			}
			if scan.selection, err = compileStoredSelection(policy); err != nil {
				return err
			}
			scan.policyID = policyID
		}
		return change(tx)
	})
}

// checkTrash finds out which photos and folders in the trash are not there any more, because
// Nextcloud or somebody else has deleted them, so that nobody is offered to restore them.
// If a photo is there after all, the next check offers it again.
func (scan *scan) checkTrash(ctx context.Context) error {
	var askedAt time.Time
	err := scan.write(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			UPDATE carlina.source_bindings SET trash_checked_at = clock_timestamp()
			WHERE source_binding_id = $1::uuid AND COALESCE(trash_checked_at < clock_timestamp() - $2::interval, TRUE)
			  AND (EXISTS (SELECT FROM carlina.source_objects WHERE source_binding_id = $1::uuid AND mutation_state = 'trashed')
				OR EXISTS (SELECT FROM carlina.source_folders WHERE source_binding_id = $1::uuid AND in_trash))
			RETURNING trash_checked_at`, scan.sourceID, trashCheckEvery).Scan(&askedAt)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("plan a look into the trash: %w", err)
	}
	cloud, ok := scan.tree.(*nextcloudTree)
	if !ok {
		return scan.checkLocalTrash(ctx, scan.tree.(*localTree), askedAt)
	}
	rows, _ := scan.connection.Query(ctx, `SELECT external_id FROM carlina.source_folders WHERE source_binding_id = $1::uuid AND in_trash`, scan.sourceID)
	folders, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("read which folders are in the trash: %w", err)
	}
	kept, certain, err := cloud.trash(ctx, folders)
	if errors.Is(err, nextcloud.ErrUnauthorized) {
		return sourceUnavailable(err)
	}
	if err != nil || !certain {
		return ctx.Err() // The scan does not depend on it.
	}
	// What came into the trash since then cannot be in the answer.
	if err := scan.write(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE carlina.source_objects
			SET trash_emptied_at = CASE WHEN trash_emptied_at IS NULL THEN clock_timestamp() END
			WHERE source_binding_id = $1::uuid AND mutation_state = 'trashed' AND updated_at < $3
			  AND (external_id = ANY($2::text[])) = (trash_emptied_at IS NOT NULL)`, scan.sourceID, kept, askedAt)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			DELETE FROM carlina.source_folders
			WHERE source_binding_id = $1::uuid AND in_trash AND external_id = ANY($2::text[]) AND external_id <> ALL($3::text[])
			  AND NOT carlina.is_moving($1::uuid, path, $4)`, scan.sourceID, folders, kept, askedAt)
		return err
	}); err != nil {
		return fmt.Errorf("record what is no longer in the trash: %w", err)
	}
	return nil
}

// finish draws the conclusions. What was not found where it was, and nowhere
// else since then, is gone only if a complete scan has missed it before: it can
// have moved to a folder that had been looked at already. So a scan that misses
// something is followed by another one at once, which lists the same folders
// again. Nothing is concluded about a folder that could not be compared this time, or
// about what the gallery is moving, because that is at another place on the disk already.
func (scan *scan) finish(ctx context.Context) error {
	const (
		compared    = `(folder.listed_etag IS NOT DISTINCT FROM folder.etag)`
		aboveFile   = `starts_with(file.path, rtrim(folder.path, '/') || '/')`
		goneFolders = `
			SELECT gone.folder_id FROM carlina.source_folders AS gone
			JOIN carlina.source_folders AS folder ON folder.folder_id = gone.parent_id AND ` + compared + `
			WHERE gone.source_binding_id = $1::uuid AND gone.absent_since < $2 AND NOT carlina.is_moving($1::uuid, gone.path)`
	)
	for more := true; more; {
		if err := scan.write(ctx, func(tx pgx.Tx) error {
			rows, err := tx.Query(ctx, `
				WITH RECURSIVE gone AS (`+goneFolders+`
					UNION
					SELECT inside.folder_id FROM carlina.source_folders AS inside JOIN gone ON gone.folder_id = inside.parent_id
				), lost AS (
					SELECT file.source_object_id FROM carlina.source_objects AS file
					LEFT JOIN carlina.source_folders AS folder ON folder.folder_id = file.folder_id
					WHERE file.source_binding_id = $1::uuid AND file.state = 'active' AND file.mutation_state = 'active'
					  AND file.absent_since < $2 AND NOT carlina.is_moving($1::uuid, file.path)
					  AND CASE WHEN folder.folder_id IS NOT NULL THEN `+compared+` ELSE NOT EXISTS (
						SELECT FROM carlina.source_folders AS folder
						WHERE folder.source_binding_id = $1::uuid AND `+aboveFile+`
						  AND folder.absent_since IS NULL AND NOT `+compared+`) END
					UNION ALL
					SELECT file.source_object_id FROM gone JOIN carlina.source_objects AS file ON file.folder_id = gone.folder_id
					WHERE file.state = 'active' AND file.mutation_state = 'active'
					LIMIT $3
				)
				UPDATE carlina.source_objects AS file
				SET state = 'missing', missing_at = clock_timestamp(), absent_since = NULL, folder_id = NULL, updated_at = clock_timestamp()
				WHERE source_object_id IN (SELECT source_object_id FROM lost)
				RETURNING source_object_id::text`, scan.sourceID, scan.lastEnd, scanWrites)
			if err != nil {
				return err
			}
			lost, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				return err
			}
			more = len(lost) > 0
			return photos.RefreshFiles(ctx, tx, lost)
		}); err != nil {
			return fmt.Errorf("record files that are gone: %w", err)
		}
	}
	next, unnoticed := scan.nextLook()
	err := scan.write(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			DELETE FROM carlina.source_folders WHERE folder_id IN (`+goneFolders+`)`, scan.sourceID, scan.lastEnd); err != nil {
			return err
		}
		// These files were uploaded to a folder that was not known yet, or theirs is
		// gone. The next scan lists all folders above them again.
		if _, err := tx.Exec(ctx, `
			WITH file AS (
				UPDATE carlina.source_objects SET absent_since = clock_timestamp()
				WHERE source_binding_id = $1::uuid AND state = 'active' AND mutation_state = 'active'
				  AND folder_id IS NULL AND absent_since IS NULL
				RETURNING path
			)
			UPDATE carlina.source_folders AS folder SET listed_etag = NULL
			WHERE folder.source_binding_id = $1::uuid AND EXISTS (
				SELECT FROM file WHERE `+aboveFile+`)`, scan.sourceID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM carlina.file_moves WHERE done_at < clock_timestamp() - interval '1 day'`); err != nil {
			return err
		}
		// Whoever wants another scan has set its time since this one began. An
		// interrupted scan may also have left something that is not decided yet.
		_, err := tx.Exec(ctx, `
			UPDATE carlina.source_bindings AS source
			SET scan_finished_at = clock_timestamp(), folders_left = NULL, changes_after_seconds = $5,
				compare_in_whole_seconds = FALSE,
				next_scan_at = CASE WHEN $4 OR source.next_scan_at > source.scan_started_at
					OR EXISTS (SELECT FROM carlina.source_folders WHERE source_binding_id = $1::uuid AND absent_since >= $2)
					OR EXISTS (SELECT FROM carlina.source_objects WHERE source_binding_id = $1::uuid
						AND state = 'active' AND mutation_state = 'active' AND absent_since >= $2)
					THEN clock_timestamp() ELSE clock_timestamp() + $3::interval END
			WHERE source_binding_id = $1::uuid`, scan.sourceID, scan.lastEnd, next, scan.again, int(unnoticed.Seconds()))
		return err
	})
	if err != nil {
		return fmt.Errorf("finish a scan: %w", err)
	}
	return nil
}

// giveUp records that the source cannot be read. Everything about its photos
// stays as it is. Nobody says when a drive is back, but it costs little to try.
func (scan *scan) giveUp(ctx context.Context, problem *unavailable) error {
	return pgx.BeginFunc(ctx, scan.connection, func(tx pgx.Tx) error {
		// Without a binding, Nextcloud has not been asked.
		if scan.binding != nil {
			if err := publish(ctx, tx, scan.binding); err != nil {
				return err
			}
		}
		if err := lockSource(ctx, tx, scan.sourceID); err != nil {
			return err
		}
		var authority int64
		if err := tx.QueryRow(ctx, `
			SELECT authority_revision FROM carlina.source_bindings WHERE source_binding_id = $1::uuid`,
			scan.sourceID).Scan(&authority); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errScanOver
			}
			return fmt.Errorf("check a source: %w", err)
		}
		if authority != scan.source.AuthorityRevision {
			return errScanOver
		}
		if _, err := tx.Exec(ctx, `
			UPDATE carlina.source_bindings
			SET unavailable_since = COALESCE(unavailable_since, clock_timestamp()), unavailable_reason = $2, folders_left = NULL,
				next_scan_at = clock_timestamp() + CASE WHEN kind = 'local_readonly' THEN interval '1 minute'
					ELSE LEAST(interval '15 minutes', GREATEST(interval '1 minute',
						clock_timestamp() - COALESCE(unavailable_since, clock_timestamp()))) END
			WHERE source_binding_id = $1::uuid`, scan.sourceID, problem.reason); err != nil {
			return fmt.Errorf("record that a source is not available: %w", err)
		}
		if problem.reason != unavailablePassword || scan.binding == nil {
			return nil
		}
		current, err := refusePassword(ctx, tx, scan.source)
		if err == nil && !current {
			return errScanOver
		}
		return err
	})
}

// refusePassword asks for another app password for a Nextcloud account. It
// reports false if the account has one already.
func refusePassword(ctx context.Context, tx pgx.Tx, source sourceAccess) (bool, error) {
	command, err := tx.Exec(ctx, `
		UPDATE carlina.connector_accounts SET state = 'reauthorization_required', updated_at = clock_timestamp()
		WHERE connector_account_id = $1::uuid AND state = 'active' AND updated_at = $2`, source.ConnectorID, source.ConnectorUpdated)
	if err != nil {
		return false, fmt.Errorf("ask for another Nextcloud password: %w", err)
	}
	return command.RowsAffected() == 1, nil
}
