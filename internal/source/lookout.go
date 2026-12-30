package source

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"sync/atomic"
	"time"
)

const (
	// quiet is how long nothing may happen in a folder before a scan begins. A file that
	// somebody has written to since then may not be complete.
	quiet = time.Second
	// longestWait is for a long copy, during which it never gets quiet.
	longestWait = 5 * time.Second
	// A scan reads the whole source, also for one photo. So changes wait after a scan, ten
	// times as long as it took.
	restAfterScan = 10
	// If the system does not say that something has changed, scans take a fiftieth of the
	// time, but there is no more than one in ten seconds.
	restWithoutNews = 50
	shortestLook    = 10 * time.Second
)

// lookout knows whether something has changed in a source since the last scan. That is all
// that it knows, and it can miss something: then a later scan finds it. A process has one
// for each source that it has scanned. While a scan runs, only that uses it.
type lookout struct {
	news    chan<- struct{}
	changed atomic.Bool
	// watches is nil if the system does not allow enough of them, and in Nextcloud.
	watches *folderWatches
	// silent: others can change something on this disk without a word of the system.
	silent     bool
	restsUntil time.Time
}

func (lookout *lookout) report() {
	lookout.changed.Store(true)
	select {
	case lookout.news <- struct{}{}:
	default:
	}
}

// lookouts are those of one process, by source.
type lookouts map[string]*lookout

// changed gives the sources to scan now, and how long the next one still has to wait.
func (all lookouts) changed(running map[string]bool) (sourceIDs []string, wait time.Duration) {
	wait = time.Hour
	for sourceID, lookout := range all {
		if running[sourceID] || !lookout.changed.Load() {
			continue
		}
		if rest := time.Until(lookout.restsUntil); rest > 0 {
			wait = min(wait, rest)
			continue
		}
		lookout.changed.Store(false)
		sourceIDs = append(sourceIDs, sourceID)
	}
	return sourceIDs, wait
}

// follow is called with the rules of all sources when they are not the same any more.
func (all lookouts) follow(before, now map[string]string, running map[string]bool) {
	for sourceID, lookout := range all {
		rules, exists := now[sourceID]
		if exists && rules != before[sourceID] {
			lookout.changed.Store(true) // Other folders need a watch now.
		}
		if !exists {
			delete(all, sourceID)
			if !running[sourceID] {
				lookout.close()
			}
		}
	}
}

// begin asks again for watches if there were not enough before.
func (lookout *lookout) begin(folder *localFolder) {
	if lookout.watches == nil {
		lookout.watches, _ = watchFolders(lookout.report)
	}
	lookout.silent = folder.silent
}

func (lookout *lookout) end() {
	if lookout != nil && lookout.watches != nil {
		lookout.watches.forget()
	}
}

func (lookout *lookout) close() {
	if lookout != nil && lookout.watches != nil {
		lookout.watches.close()
		lookout.watches = nil
	}
}

// watch is called before a folder is listed, so that nothing is missed in between. What the
// folders of the source leave out needs none.
func (scan *scan) watch(folder scanFolder) error {
	lookout := scan.lookout
	tree, local := scan.tree.(*localTree)
	if lookout == nil || lookout.watches == nil || !local {
		return nil
	}
	below, err := RootRelativeSelectionPath(scan.source.chosen(), folder.Path)
	if err != nil {
		return err
	}
	if scan.selection.leavesOut(below) {
		return nil
	}
	err = lookout.watches.add(tree.folder, folder.Path)
	if errors.Is(err, fs.ErrPermission) && below != "/" {
		return nil // The watch of the folder above says when the gallery may read it.
	}
	if err != nil {
		// Other programs share the limit. With only some of the folders watched, they
		// would have nothing left, and the scans would have to be as frequent.
		lookout.close()
	}
	return nil
}

// unfinished is true for a file that somebody may still be writing. Then there has to be
// another scan, also if the last change was before the folder was watched.
func (scan *scan) unfinished(file found) bool {
	if scan.lookout == nil || scan.source.Kind != "local_readonly" {
		return false
	}
	age := time.Since(*file.ModifiedAt)
	if age < 0 || age >= quiet {
		return false
	}
	scan.lookout.changed.Store(true)
	scan.copying = true
	return true
}

// rest is how long changes wait after this scan.
func (scan *scan) rest() time.Duration {
	if scan.copying {
		return max(longestWait, restAfterScan*scan.cost())
	}
	return max(quiet, restAfterScan*scan.cost())
}

// cost is what the scan would have taken if nothing had changed.
func (scan *scan) cost() time.Duration { return time.Since(scan.began) - scan.writing }

// nextLook says when to look again if nobody asks for it, and how long a change in the
// source can go unnoticed.
func (scan *scan) nextLook() (next, unnoticed time.Duration) {
	switch {
	case scan.lookout == nil || scan.source.Kind != "local_readonly":
		return scan.interval, scan.interval
	case scan.lookout.watches != nil && !scan.lookout.silent:
		return scan.interval, 0
	}
	next = min(scan.interval, max(shortestLook, restWithoutNews*scan.cost()))
	return next, next
}

// askForScans is for sources in which something has changed.
func (coordinator *Coordinator) askForScans(ctx context.Context, sourceIDs []string) error {
	if len(sourceIDs) == 0 {
		return nil
	}
	if _, err := coordinator.repository.pool.Exec(ctx, `
		UPDATE carlina.source_bindings SET next_scan_at = clock_timestamp() WHERE source_binding_id = ANY($1::uuid[])`, sourceIDs); err != nil {
		return fmt.Errorf("ask for scans: %w", err)
	}
	return nil
}
