//go:build linux

package source

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// localFolder is an open folder that somebody chose. What it opens stays below
// it: no symbolic link is followed and no other drive entered.
type localFolder struct {
	fd    int
	path  string // relative to the folder that the operator offers
	mount uint64
	// inodesLast is false on disks that number their files anew at times.
	inodesLast bool
	// silent is true on disks where others can change something without a word.
	silent bool
	// identity tells this folder from an empty one that is there while its drive
	// is not. It is empty if the disk cannot say.
	identity string
}

// openLocalFolder opens the folder at chosen in the folder at root. Other drives
// may lie on the way to it.
func openLocalFolder(root, chosen string) (*localFolder, error) {
	// Resolving the whole path in one kernel operation leaves no moment in which
	// somebody could exchange a part of it for a symbolic link.
	slash, err := unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, localUnixError(err)
	}
	defer unix.Close(slash) //nolint:errcheck
	fd, err := openLocalPath(slash, root+chosen, unix.O_PATH|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	stat, err := statLocal(fd, "")
	if err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	disk := diskKind(fd)
	folder := &localFolder{fd: fd, path: chosen, mount: stat.Mnt_id, inodesLast: inodesLast(disk), silent: silentDisk(disk)}
	folder.identity = localIdentity(folder.inode(stat))
	return folder, nil
}

func openLocalPath(directory int, relative string, flags int, resolve uint64) (int, error) {
	relative = strings.Trim(relative, "/")
	if relative == "" {
		relative = "."
	}
	fd, err := unix.Openat2(directory, relative, &unix.OpenHow{
		Flags:   uint64(flags | unix.O_CLOEXEC | unix.O_NOFOLLOW),
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_MAGICLINKS | unix.RESOLVE_NO_SYMLINKS | resolve,
	})
	if err != nil {
		return -1, localUnixError(err)
	}
	return fd, nil
}

func (folder *localFolder) Close() {
	_ = unix.Close(folder.fd)
}

// openInside opens something by its path, which is relative to the folder that
// the operator offers, like all paths of a scan.
func (folder *localFolder) openInside(entryPath string, flags int) (int, error) {
	relative, err := localPathRelativeTo(folder.path, entryPath)
	if err != nil {
		return -1, err
	}
	return openLocalPath(folder.fd, relative, flags, unix.RESOLVE_NO_XDEV)
}

// list reads one folder without opening its files. What cannot be a photo or a
// folder with photos has a reason instead of its other properties. The trash of the
// gallery and files that are still being written are left out without a word.
func (folder *localFolder) list(ctx context.Context, directory string, otherDrives bool) (entries []LocalEntry, err error) {
	fd, err := folder.openInside(directory, unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return nil, err
	}
	opened := os.NewFile(uintptr(fd), "local-source-directory")
	defer opened.Close()
	names, err := opened.Readdirnames(-1)
	if err != nil {
		return nil, fmt.Errorf("read local source directory: %w", localUnixError(err))
	}
	entries = make([]LocalEntry, 0, len(names))
	for _, name := range names {
		// On a network drive, a large folder takes minutes.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if name == trashFolder {
			continue
		}
		entryPath := joinLocalPath(directory, name)
		if _, err := NormalizeLocalSourcePath(entryPath); err != nil {
			entries = append(entries, LocalEntry{Name: name, Skipped: skippedName})
			continue
		}
		stat, err := statLocal(fd, name)
		if errors.Is(err, ErrNotFound) {
			continue // deleted a moment ago
		}
		entry := LocalEntry{Path: entryPath, Name: name}
		switch kind := stat.Mode & unix.S_IFMT; {
		case err != nil:
			entry.Skipped = skippedUnreadable
		case kind == unix.S_IFREG && strings.HasSuffix(name, partSuffix):
			continue
		case kind == unix.S_IFLNK:
			entry.Skipped = skippedLink
		case kind != unix.S_IFDIR && kind != unix.S_IFREG:
			entry.Skipped = skippedSpecial
		case stat.Mnt_id != folder.mount && !otherDrives:
			entry.Skipped = skippedDrive
		case kind == unix.S_IFREG && unix.Faccessat(fd, name, unix.R_OK, unix.AT_EACCESS) != nil:
			entry.Skipped = skippedForbidden
		default:
			entry = folder.entry(entryPath, stat)
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func (folder *localFolder) open(filePath string) (*localFile, error) {
	// O_PATH does not touch the file itself, so that a device or a pipe is found
	// out before it is opened.
	found, err := folder.openInside(filePath, unix.O_PATH)
	if err != nil {
		return nil, err
	}
	defer unix.Close(found) //nolint:errcheck
	stat, err := statLocal(found, "")
	if err != nil {
		return nil, err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, ErrLocalUnsafe
	}
	fd, err := unix.Open(openedPath(found), unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, localUnixError(err)
	}
	return &localFile{file: os.NewFile(uintptr(fd), "local-source-file"), entry: folder.entry(filePath, stat),
		changedAt: stat.Ctime, remaining: int64(stat.Size)}, nil
}

// openedPath leads to what is open, wherever it is by now.
func openedPath(fd int) string { return "/proc/self/fd/" + strconv.Itoa(fd) }

func (folder *localFolder) entry(entryPath string, stat unix.Statx_t) LocalEntry {
	inode := folder.inode(stat)
	entry := LocalEntry{
		Path: entryPath, Name: path.Base(entryPath), IsCollection: stat.Mode&unix.S_IFMT == unix.S_IFDIR,
		ExternalID: localIdentity(inode),
		Size:       int64(stat.Size),
		// The database keeps microseconds.
		ModifiedAt: time.Unix(stat.Mtime.Sec, int64(stat.Mtime.Nsec)).UTC().Truncate(time.Microsecond),
	}
	// Without a number that lasts, a file is what is at its path. So is one with
	// several names, because each of them can be a photo.
	if inode == "" || (!entry.IsCollection && stat.Nlink > 1) {
		entry.ExternalID = localPathIdentity(entryPath)
	}
	if folder.inodesLast {
		inode = strconv.FormatUint(stat.Ino, 10) + inode
	}
	entry.ETag = `"local-v2-` + localDigest(inode, strconv.FormatUint(stat.Size, 10),
		strconv.FormatInt(stat.Mtime.Sec, 10), strconv.FormatUint(uint64(stat.Mtime.Nsec), 10)) + `"`
	return entry
}

// localIdentity belongs to a file or folder for as long as it exists.
func localIdentity(inode string) string {
	if inode == "" {
		return ""
	}
	return "local-v2-" + localDigest("inode", inode)
}

func localPathIdentity(path string) string { return "local-v2-" + localDigest("path", path) }

// inode is a number that no other file on the disk has or had. The number of a
// deleted file is given to a new one, so it takes the time of birth with it.
func (folder *localFolder) inode(stat unix.Statx_t) string {
	if !folder.inodesLast || stat.Mask&unix.STATX_BTIME == 0 {
		return ""
	}
	return fmt.Sprintf("%d.%d.%d", stat.Ino, stat.Btime.Sec, stat.Btime.Nsec)
}

// diskKind is the number of a file system, or zero if the disk does not say.
var diskKind = func(fd int) uint32 {
	var disk unix.Statfs_t
	if err := unix.Fstatfs(fd, &disk); err != nil {
		return 0
	}
	return uint32(disk.Type)
}

// inodesLast knows the disks and network drives that give their files other
// numbers after a restart. They are mostly FAT, and what runs outside the kernel.
func inodesLast(disk uint32) bool {
	switch disk {
	case 0, unix.MSDOS_SUPER_MAGIC, unix.EXFAT_SUPER_MAGIC, unix.FUSE_SUPER_MAGIC, unix.V9FS_MAGIC,
		unix.SMB_SUPER_MAGIC, unix.CIFS_SUPER_MAGIC, unix.SMB2_SUPER_MAGIC:
		return false
	}
	return true
}

func localDigest(parts ...string) string {
	digest := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(digest[:])
}

// statLocal describes name in an open directory, or what is open itself if name
// is empty. It never follows a symbolic link.
func statLocal(fd int, name string) (unix.Statx_t, error) {
	const required = unix.STATX_TYPE | unix.STATX_MODE | unix.STATX_NLINK | unix.STATX_INO | unix.STATX_SIZE |
		unix.STATX_MTIME | unix.STATX_CTIME | unix.STATX_MNT_ID
	flags := unix.AT_SYMLINK_NOFOLLOW | unix.AT_NO_AUTOMOUNT
	if name == "" {
		flags |= unix.AT_EMPTY_PATH
	}
	var stat unix.Statx_t
	if err := unix.Statx(fd, name, flags, required|unix.STATX_BTIME, &stat); err != nil {
		return stat, localUnixError(err)
	}
	if stat.Mask&required != required {
		return stat, ErrLocalUnsafe
	}
	return stat, nil
}

// localFile reads an open file, or a part of it. It gives away the last bytes
// only if the file has not changed since it was opened. A reader that expects a
// certain length then notices that something is missing, instead of getting a mix
// of the old and the new content.
type localFile struct {
	file      *os.File
	entry     LocalEntry
	changedAt unix.StatxTimestamp
	remaining int64
}

// section limits reading to a part of the file.
func (file *localFile) section(start, length int64) error {
	file.remaining = length
	_, err := file.file.Seek(start, io.SeekStart)
	return err
}

func (file *localFile) Read(buffer []byte) (int, error) {
	if file.remaining == 0 {
		return 0, io.EOF
	}
	if int64(len(buffer)) > file.remaining {
		buffer = buffer[:file.remaining]
	}
	count, err := file.file.Read(buffer)
	if errors.Is(err, io.EOF) {
		return 0, ErrChanged
	}
	if err != nil {
		return count, err
	}
	file.remaining -= int64(count)
	if file.remaining == 0 {
		// The time of the last change cannot be set back, unlike the others.
		stat, err := statLocal(int(file.file.Fd()), "")
		if err != nil || stat.Ctime != file.changedAt {
			return 0, ErrChanged
		}
	}
	return count, nil
}

func (file *localFile) Close() error {
	return file.file.Close()
}

func localUnixError(err error) error {
	switch {
	case errors.Is(err, unix.ENOENT):
		return ErrNotFound
	case errors.Is(err, unix.ENOTDIR), errors.Is(err, unix.EXDEV), errors.Is(err, unix.ELOOP),
		errors.Is(err, unix.EACCES), errors.Is(err, unix.EPERM),
		errors.Is(err, unix.EAGAIN), errors.Is(err, unix.ESTALE):
		return fmt.Errorf("%w: %w", ErrLocalUnsafe, err)
	default:
		return fmt.Errorf("open local source safely: %w", err)
	}
}
