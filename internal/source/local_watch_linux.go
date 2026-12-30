//go:build linux

package source

import (
	"encoding/binary"
	"errors"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
)

// watchedChanges are those that a scan can see. That a file is being written says
// nothing yet, but its end does.
const watchedChanges = unix.IN_CREATE | unix.IN_CLOSE_WRITE | unix.IN_ATTRIB | unix.IN_MOVED_FROM | unix.IN_MOVED_TO |
	unix.IN_DELETE | unix.IN_DELETE_SELF | unix.IN_MOVE_SELF

// addWatch is another one in tests, because only root can lower the limits of the system.
var addWatch = unix.InotifyAddWatch

// folderWatches let the kernel say when something happens in some folders.
type folderWatches struct {
	fd     int
	events *os.File
	// looked has the number of the last scan that listed each folder.
	looked map[int]int
	scan   int
}

// watchFolders calls report after each change, when it is quiet again.
func watchFolders(report func()) (*folderWatches, error) {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return nil, err
	}
	watches := &folderWatches{fd: fd, events: os.NewFile(uintptr(fd), "inotify"), looked: make(map[int]int)}
	go watches.listen(report)
	return watches, nil
}

func (watches *folderWatches) close() { _ = watches.events.Close() }

// add watches a folder, or goes on with it. A folder that cannot be opened is a matter
// for whoever lists it. An error means that the system allows no more.
func (watches *folderWatches) add(folder *localFolder, path string) error {
	fd, err := folder.openInside(path, unix.O_PATH|unix.O_DIRECTORY)
	if err != nil {
		return nil
	}
	defer unix.Close(fd) //nolint:errcheck
	watch, err := addWatch(watches.fd, openedPath(fd), watchedChanges|unix.IN_ONLYDIR)
	if errors.Is(err, unix.EACCES) {
		return nil
	}
	if err == nil {
		watches.looked[watch] = watches.scan
	}
	return err
}

// forget ends the watches of folders that the last scan did not list, for example
// because they are somewhere else now.
func (watches *folderWatches) forget() {
	for watch, scan := range watches.looked {
		if scan != watches.scan {
			// The kernel has already done it for folders that do not exist any more.
			_, _ = unix.InotifyRmWatch(watches.fd, uint32(watch))
			delete(watches.looked, watch)
		}
	}
	watches.scan++
}

func (watches *folderWatches) listen(report func()) {
	for watches.wait(time.Time{}) {
		enough := time.Now().Add(longestWait)
		for {
			calm := time.Now().Add(quiet)
			if calm.After(enough) {
				calm = enough
			}
			if !watches.wait(calm) {
				break
			}
		}
		report()
	}
}

// wait reports false if nothing has changed until then, or if the watches are closed.
func (watches *folderWatches) wait(until time.Time) bool {
	if err := watches.events.SetReadDeadline(until); err != nil {
		return false
	}
	buffer := make([]byte, 64<<10)
	for {
		length, err := watches.events.Read(buffer)
		if err != nil {
			return false
		}
		if changesPhotos(buffer[:length]) {
			return true
		}
	}
}

// changesPhotos looks at the events of the kernel. A file that is no picture changes
// nothing, and other programs may write to one all the time.
func changesPhotos(events []byte) bool {
	for len(events) >= unix.SizeofInotifyEvent {
		mask, length := binary.NativeEndian.Uint32(events[4:]), binary.NativeEndian.Uint32(events[12:])
		events = events[unix.SizeofInotifyEvent:]
		name := strings.TrimRight(string(events[:length]), "\x00")
		events = events[length:]
		_, picture := imageformat.FromFilename(name)
		switch {
		case mask&unix.IN_IGNORED != 0: // the end of a watch
		case name == trashFolder:
		case name == "", mask&unix.IN_ISDIR != 0, picture:
			return true
		}
	}
	return false
}

// silentDisk knows the disks on which others can change something without a word: they
// do so on another computer, or outside the kernel. The folders of Docker Desktop are
// among them.
func silentDisk(disk uint32) bool {
	switch disk {
	case 0, unix.NFS_SUPER_MAGIC, unix.SMB_SUPER_MAGIC, unix.CIFS_SUPER_MAGIC, unix.SMB2_SUPER_MAGIC, unix.CEPH_SUPER_MAGIC,
		unix.AFS_SUPER_MAGIC, unix.AFS_FS_MAGIC, unix.CODA_SUPER_MAGIC, unix.OCFS2_SUPER_MAGIC, unix.FUSE_SUPER_MAGIC, unix.V9FS_MAGIC:
		return true
	}
	return false
}
