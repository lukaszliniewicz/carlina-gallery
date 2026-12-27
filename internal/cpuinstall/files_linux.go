//go:build linux

package cpuinstall

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/sys/unix"
)

const markerName = "installation.json"
const maximumEntries = 100000

type tree struct {
	fd, parent     int
	name, absolute string
	uid            uint32
	created        bool
}
type entry struct {
	Name      string `json:"name"`
	Size      int64  `json:"size"`
	Mode      uint32 `json:"mode"`
	Directory bool   `json:"directory,omitempty"`
}
type receipt struct {
	Version        int     `json:"version"`
	Profile        string  `json:"profile"`
	ManifestSHA256 string  `json:"manifest_sha256"`
	SourceSHA256   string  `json:"source_sha256"`
	State          string  `json:"state"`
	Venv           bool    `json:"venv,omitempty"`
	Inventory      []entry `json:"inventory,omitempty"`
}

func secureDirectory(fd int, uid uint32) error {
	var s unix.Stat_t
	if unix.Fstat(fd, &s) != nil || s.Mode&unix.S_IFMT != unix.S_IFDIR || s.Uid != uid || s.Mode&0022 != 0 || s.Mode&07000 != 0 {
		return ErrConflict
	}
	return nil
}

// All production ancestors are opened without links and retained by descriptor.
func openTree(absolute string, uid uint32, create bool) (*tree, error) {
	if !filepath.IsAbs(absolute) || filepath.Clean(absolute) != absolute || absolute == "/" {
		return nil, ErrConflict
	}
	fd, e := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if e != nil {
		return nil, ErrFilesystem
	}
	if e = secureDirectory(fd, uid); e != nil {
		unix.Close(fd)
		return nil, e
	}
	parts := strings.Split(strings.TrimPrefix(absolute, "/"), "/")
	for _, name := range parts[:len(parts)-1] {
		next, e := unix.Openat(fd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		unix.Close(fd)
		if e != nil {
			if !create && errors.Is(e, unix.ENOENT) {
				return nil, os.ErrNotExist
			}
			return nil, ErrConflict
		}
		fd = next
		if e = secureDirectory(fd, uid); e != nil {
			unix.Close(fd)
			return nil, e
		}
	}
	return openTreeAt(fd, parts[len(parts)-1], absolute, uid, create)
}
func openTreeAt(parent int, name, absolute string, uid uint32, create bool) (*tree, error) {
	created := false
	fd, e := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if errors.Is(e, unix.ENOENT) && create {
		if e = unix.Mkdirat(parent, name, 0755); e != nil {
			unix.Close(parent)
			return nil, ErrFilesystem
		}
		created = true
		fd, e = unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if e == nil {
			e = unix.Fchmod(fd, 0755)
		}
		if e == nil {
			e = unix.Fsync(parent)
		}
		if e != nil {
			if fd >= 0 {
				unix.Close(fd)
			}
			unix.Close(parent)
			return nil, ErrFilesystem
		}
	}
	if e != nil {
		unix.Close(parent)
		if errors.Is(e, unix.ENOENT) {
			return nil, os.ErrNotExist
		}
		return nil, ErrConflict
	}
	t := &tree{fd: fd, parent: parent, name: name, absolute: absolute, uid: uid, created: created}
	if e = secureDirectory(fd, uid); e != nil {
		t.close()
		return nil, e
	}
	var s unix.Stat_t
	if unix.Fstat(fd, &s) != nil || s.Mode&0777 != 0755 {
		t.close()
		return nil, ErrConflict
	}
	return t, nil
}
func (t *tree) close() { _ = unix.Close(t.fd); _ = unix.Close(t.parent) }
func (t *tree) current() error {
	var a, b unix.Stat_t
	if unix.Fstat(t.fd, &a) != nil || unix.Fstatat(t.parent, t.name, &b, unix.AT_SYMLINK_NOFOLLOW) != nil || a.Dev != b.Dev || a.Ino != b.Ino || b.Mode&unix.S_IFMT != unix.S_IFDIR {
		return ErrConflict
	}
	return nil
}
func (t *tree) open(name string, flags int, mode uint32) (*os.File, error) {
	if !safeRelative(name) {
		return nil, ErrConflict
	}
	fd, e := unix.Openat2(t.fd, name, &unix.OpenHow{Flags: uint64(flags | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK), Mode: uint64(mode), Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV})
	if e != nil {
		return nil, e
	}
	return os.NewFile(uintptr(fd), name), nil
}
func (t *tree) regular(name string) (*os.File, error) {
	f, e := t.open(name, unix.O_RDONLY, 0)
	if e != nil {
		return nil, e
	}
	var s unix.Stat_t
	if unix.Fstat(int(f.Fd()), &s) != nil || s.Mode&unix.S_IFMT != unix.S_IFREG || s.Nlink != 1 || s.Uid != t.uid || s.Mode&0022 != 0 || s.Mode&07000 != 0 {
		f.Close()
		return nil, ErrConflict
	}
	return f, nil
}
func (t *tree) syncDir(name string) error {
	var f *os.File
	var e error
	if name == "." {
		fd, err := unix.Openat(t.fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		e = err
		if e == nil {
			f = os.NewFile(uintptr(fd), ".")
		}
	} else {
		f, e = t.open(name, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	}
	if e != nil {
		return ErrFilesystem
	}
	defer f.Close()
	if f.Sync() != nil {
		return ErrFilesystem
	}
	return nil
}

func (t *tree) mkdir(name string) error {
	if name == "." {
		return nil
	}
	if !safeRelative(name) {
		return ErrConflict
	}
	prefix := ""
	for _, part := range strings.Split(name, "/") {
		if prefix == "" {
			prefix = part
		} else {
			prefix += "/" + part
		}
		f, e := t.open(prefix, unix.O_RDONLY|unix.O_DIRECTORY, 0)
		if errors.Is(e, unix.ENOENT) {
			if unix.Mkdirat(t.fd, prefix, 0755) != nil {
				return ErrFilesystem
			}
			f, e = t.open(prefix, unix.O_RDONLY|unix.O_DIRECTORY, 0)
			if e == nil {
				e = f.Chmod(0755)
				if e == nil {
					e = f.Sync()
				}
				if e == nil {
					e = t.syncDir(path.Dir(prefix))
				}
			}
		}
		if e != nil {
			if f != nil {
				f.Close()
			}
			return ErrConflict
		}
		e = secureDirectory(int(f.Fd()), t.uid)
		f.Close()
		if e != nil {
			return e
		}
	}
	if unix.Fsync(t.fd) != nil {
		return ErrFilesystem
	}
	return nil
}

const freeSpaceFloor int64 = 1 << 30

// Compare in filesystem blocks so large available counts cannot overflow a
// byte multiplication. Admission keeps the floor after the planned write.
func spaceAdmission(availableBlocks uint64, blockSize, additionalBytes int64) error {
	if blockSize <= 0 {
		return ErrFilesystem
	}
	if additionalBytes < 0 || additionalBytes > math.MaxInt64-freeSpaceFloor {
		return ErrSpace
	}
	needed := uint64(additionalBytes + freeSpaceFloor)
	block := uint64(blockSize)
	blocks := needed / block
	if needed%block != 0 {
		blocks++
	}
	if availableBlocks < blocks {
		return ErrSpace
	}
	return nil
}
func (t *tree) space(additionalBytes int64) error {
	var s unix.Statfs_t
	if unix.Fstatfs(t.fd, &s) != nil {
		return ErrFilesystem
	}
	return spaceAdmission(s.Bavail, s.Bsize, additionalBytes)
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(b []byte) (int, error) {
	if e := r.ctx.Err(); e != nil {
		return 0, e
	}
	return r.r.Read(b)
}
func (t *tree) hash(ctx context.Context, name string, size int64, digest string) error {
	f, e := t.regular(name)
	if e != nil {
		return ErrConflict
	}
	defer f.Close()
	s, e := f.Stat()
	if e != nil || s.Size() != size || s.Mode().Perm() != 0644 {
		return ErrConflict
	}
	h := sha256.New()
	n, e := io.Copy(h, io.LimitReader(contextReader{ctx, f}, size+1))
	if ctx.Err() != nil {
		return ErrCanceled
	}
	if e != nil || n != size || hex.EncodeToString(h.Sum(nil)) != digest {
		return ErrConflict
	}
	return nil
}
func (t *tree) readReceipt() (receipt, error) {
	f, e := t.regular(markerName)
	if e != nil {
		return receipt{}, ErrConflict
	}
	defer f.Close()
	dec := json.NewDecoder(io.LimitReader(f, 32<<20))
	dec.DisallowUnknownFields()
	var r receipt
	if dec.Decode(&r) != nil || dec.Decode(new(any)) != io.EOF || r.Version != 1 || (r.State != "incomplete" && r.State != "complete" && r.State != "removing" && r.State != "removed") || len(r.Inventory) > maximumEntries {
		return receipt{}, ErrConflict
	}
	return r, nil
}
func (t *tree) unlinkRegular(name string) error {
	f, e := t.regular(name)
	if errors.Is(e, unix.ENOENT) {
		return nil
	}
	if e != nil {
		return ErrConflict
	}
	f.Close()
	if unix.Unlinkat(t.fd, name, 0) != nil {
		return ErrFilesystem
	}
	return nil
}
func (t *tree) writeReceipt(r receipt, first bool) error {
	b, e := json.Marshal(r)
	if e != nil {
		return ErrFilesystem
	}
	temp := ".installation.json.partial"
	if e = t.unlinkRegular(temp); e != nil {
		return e
	}
	f, e := t.open(temp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0644)
	if e != nil {
		return ErrFilesystem
	}
	if e = f.Chmod(0644); e == nil {
		_, e = f.Write(b)
	}
	if e == nil {
		e = f.Sync()
	}
	ce := f.Close()
	if e != nil || ce != nil {
		return ErrFilesystem
	}
	flags := uint(0)
	if first {
		flags = unix.RENAME_NOREPLACE
	}
	if unix.Renameat2(t.fd, temp, t.fd, markerName, flags) != nil {
		return ErrFilesystem
	}
	if unix.Fsync(t.fd) != nil {
		return ErrFilesystem
	}
	return nil
}

// Verified content is published atomically without replacing any existing path.
func (t *tree) publish(ctx context.Context, name string, size int64, digest string, fill func(io.Writer) error) error {
	if f, e := t.regular(name); e == nil {
		f.Close()
		return t.hash(ctx, name, size, digest)
	} else if !errors.Is(e, unix.ENOENT) {
		return ErrConflict
	}
	if e := t.mkdir(path.Dir(name)); e != nil {
		return e
	}
	temp := path.Join(path.Dir(name), "."+path.Base(name)+".partial")
	// A crash after verification/fsync but before rename can leave a complete
	// private temporary file. Reuse it only after checking the exact bytes again.
	if existing, err := t.regular(temp); err == nil {
		existing.Close()
		if err = t.hash(ctx, temp, size, digest); err == nil {
			if unix.Renameat2(t.fd, temp, t.fd, name, unix.RENAME_NOREPLACE) != nil {
				return ErrConflict
			}
			return t.syncDir(path.Dir(name))
		} else if ctx.Err() != nil {
			return ErrCanceled
		}
	} else if !errors.Is(err, unix.ENOENT) {
		return ErrConflict
	}
	if e := t.unlinkRegular(temp); e != nil {
		return e
	}
	f, e := t.open(temp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0644)
	if e != nil {
		return ErrFilesystem
	}
	defer func() { f.Close(); _ = t.unlinkRegular(temp) }()
	if e = f.Chmod(0644); e != nil {
		return ErrFilesystem
	}
	if e = fill(f); e != nil {
		return closedError(e)
	}
	if ctx.Err() != nil {
		return ErrCanceled
	}
	if e = f.Sync(); e != nil {
		return ErrFilesystem
	}
	if e = f.Close(); e != nil {
		return ErrFilesystem
	}
	if e = t.hash(ctx, temp, size, digest); e != nil {
		return ErrVerify
	}
	if unix.Renameat2(t.fd, temp, t.fd, name, unix.RENAME_NOREPLACE) != nil {
		return ErrConflict
	}
	return t.syncDir(path.Dir(name))
}
func (t *tree) inventory(ctx context.Context) ([]entry, error) {
	var entries []entry
	var walk func(string, int) error
	walk = func(dir string, depth int) error {
		if ctx.Err() != nil {
			return ErrCanceled
		}
		if depth > 128 {
			return ErrConflict
		}
		var f *os.File
		var e error
		if dir == "" {
			fd, err := unix.Openat(t.fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
			e = err
			if e == nil {
				f = os.NewFile(uintptr(fd), ".")
			}
		} else {
			f, e = t.open(dir, unix.O_RDONLY|unix.O_DIRECTORY, 0)
		}
		if e != nil {
			return ErrConflict
		}
		if e = secureDirectory(int(f.Fd()), t.uid); e != nil {
			f.Close()
			return e
		}
		names, e := f.Readdirnames(maximumEntries + 1)
		f.Close()
		if e != nil && e != io.EOF {
			return ErrFilesystem
		}
		if len(names) > maximumEntries {
			return ErrConflict
		}
		sort.Strings(names)
		for _, name := range names {
			p := path.Join(dir, name)
			if p == markerName {
				continue
			}
			if len(entries) >= maximumEntries {
				return ErrConflict
			}
			child, e := t.open(p, unix.O_RDONLY, 0)
			if e != nil {
				return ErrConflict
			}
			var s unix.Stat_t
			e = unix.Fstat(int(child.Fd()), &s)
			child.Close()
			if e != nil || s.Uid != t.uid || s.Mode&0022 != 0 || s.Mode&07000 != 0 {
				return ErrConflict
			}
			kind := s.Mode & unix.S_IFMT
			if kind != unix.S_IFDIR && (kind != unix.S_IFREG || s.Nlink != 1) {
				return ErrConflict
			}
			item := entry{p, s.Size, uint32(s.Mode & 0777), kind == unix.S_IFDIR}
			if item.Directory {
				item.Size = 0
			}
			entries = append(entries, item)
			if item.Directory {
				if e = walk(p, depth+1); e != nil {
					return e
				}
			}
		}
		return nil
	}
	if e := walk("", 0); e != nil {
		return nil, e
	}
	return entries, nil
}
func (t *tree) removeEntries(ctx context.Context, entries []entry, prefix string) error {
	for j := len(entries) - 1; j >= 0; j-- {
		if ctx.Err() != nil {
			return ErrCanceled
		}
		e := entries[j]
		if prefix != "" && e.Name != prefix && !strings.HasPrefix(e.Name, prefix+"/") {
			continue
		}
		flags := 0
		if e.Directory {
			flags = unix.AT_REMOVEDIR
		}
		if unix.Unlinkat(t.fd, e.Name, flags) != nil {
			return ErrFilesystem
		}
	}
	if unix.Fsync(t.fd) != nil {
		return ErrFilesystem
	}
	return nil
}
