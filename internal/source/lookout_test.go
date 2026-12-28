//go:build linux

package source

import (
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestHowLongAChangeGoesUnnoticed(t *testing.T) {
	t.Parallel()
	const interval = 15 * time.Minute
	watching := func(disk uint32) *lookout { return &lookout{watches: &folderWatches{}, silent: silentDisk(disk)} }
	for name, test := range map[string]struct {
		kind            string
		lookout         *lookout
		took, writing   time.Duration
		next, unnoticed time.Duration
	}{
		"a disk":               {"local_readonly", watching(unix.EXT4_SUPER_MAGIC), time.Minute, 0, interval, 0},
		"a USB drive":          {"local_readonly", watching(unix.EXFAT_SUPER_MAGIC), time.Minute, 0, interval, 0},
		"a network drive":      {"local_readonly", watching(unix.NFS_SUPER_MAGIC), 0, 0, 10 * time.Second, 10 * time.Second},
		"Docker Desktop":       {"local_readonly", watching(unix.FUSE_SUPER_MAGIC), 2 * time.Second, 0, 100 * time.Second, 100 * time.Second},
		"in WSL":               {"local_readonly", watching(unix.V9FS_MAGIC), time.Minute, 58 * time.Second, 100 * time.Second, 100 * time.Second},
		"a slow network drive": {"local_readonly", watching(unix.CIFS_SUPER_MAGIC), time.Minute, 0, interval, interval},
		"too many folders":     {"local_readonly", &lookout{}, 0, 0, 10 * time.Second, 10 * time.Second},
		"Nextcloud":            {"nextcloud_dav", &lookout{}, 0, 0, interval, interval},
		"one scan only":        {"local_readonly", nil, 0, 0, interval, interval},
	} {
		scan := &scan{lookout: test.lookout, interval: interval, began: time.Now().Add(-test.took), writing: test.writing}
		scan.source.Kind = test.kind
		next, unnoticed := scan.nextLook()
		if next.Round(time.Second) != test.next || unnoticed.Round(time.Second) != test.unnoticed {
			t.Errorf("%s: the next look comes after %v, and a change goes unnoticed for %v", name, next, unnoticed)
		}
	}
}
