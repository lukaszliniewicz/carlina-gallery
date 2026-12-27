//go:build linux

package cpuinstall

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const pythonPath = "/usr/bin/python3.12"
const requirementsName = "requirements.lock"

// The reviewed profile expands to about 1GiB; allow package/bytecode/temp
// overhead before recreating the venv. This is disk admission, not RAM policy.
const venvWriteHeadroom int64 = 3 << 29

// Set a safe child umask without changing this multithreaded Go process.
const pythonModuleRunner = "import os, runpy, sys; os.umask(0o022); sys.argv=sys.argv[1:]; runpy.run_module(sys.argv[0], run_name='__main__')"

type installer struct {
	root    string
	payload payload
	open    func(bool) (*tree, error)
	run     runner
	client  *http.Client
	free    func(*tree, int64) error
	// This hook has no exported setter; only tagged integration tests supply a
	// loader for already verified local artifacts, and publish still rehashes it.
	artifactSource func(context.Context, artifact, io.Writer) error
}

func production() (installer, error) {
	if os.Geteuid() != 0 {
		return installer{}, ErrPermission
	}
	if runtime.GOARCH != "amd64" {
		return installer{}, ErrUnavailable
	}
	b, e := os.ReadFile("/etc/os-release")
	if e != nil {
		return installer{}, ErrUnavailable
	}
	fields := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if ok {
			fields[k] = strings.Trim(v, "\"'")
		}
	}
	if fields["ID"] != "ubuntu" || fields["VERSION_ID"] != "24.04" {
		return installer{}, ErrUnavailable
	}
	p, e := loadPayload()
	if e != nil {
		return installer{}, e
	}
	return installer{root: Root, payload: p, open: func(create bool) (*tree, error) { return openTree(Root, 0, create) }, run: runCommand, client: downloadClient(), free: (*tree).space}, nil
}
func installPlatform(ctx context.Context) (Result, error) {
	if ctx == nil || ctx.Err() != nil {
		return Result{}, ErrCanceled
	}
	i, e := production()
	if e != nil {
		return Result{}, e
	}
	defer i.client.CloseIdleConnections()
	result, err := i.install(ctx)
	return result, closedError(err)
}
func verifyPlatform(ctx context.Context) error {
	if ctx == nil || ctx.Err() != nil {
		return ErrCanceled
	}
	i, e := production()
	if e != nil {
		return e
	}
	defer i.client.CloseIdleConnections()
	return closedError(i.verify(ctx))
}
func verifyRemovedPlatform(ctx context.Context) error {
	if ctx == nil || ctx.Err() != nil {
		return ErrCanceled
	}
	i, e := production()
	if e != nil {
		return e
	}
	defer i.client.CloseIdleConnections()
	return closedError(i.verifyRemoved(ctx))
}
func removePlatform(ctx context.Context) error {
	if ctx == nil || ctx.Err() != nil {
		return ErrCanceled
	}
	i, e := production()
	if e != nil {
		return e
	}
	defer i.client.CloseIdleConnections()
	return closedError(i.remove(ctx))
}
func (i installer) newReceipt() receipt {
	return receipt{Version: 1, Profile: i.payload.profile.Profile, ManifestSHA256: i.payload.manifestDigest, SourceSHA256: i.payload.sourceDigest, State: "incomplete"}
}
func (i installer) owned(r receipt) bool {
	return r.Version == 1 && r.Profile == i.payload.profile.Profile && r.ManifestSHA256 == i.payload.manifestDigest && r.SourceSHA256 == i.payload.sourceDigest
}
func (i installer) requirements() []byte {
	wheels := append([]artifact(nil), i.payload.profile.Wheels...)
	sort.Slice(wheels, func(a, b int) bool { return canonicalPackage(wheels[a].Package) < canonicalPackage(wheels[b].Package) })
	var b strings.Builder
	for _, a := range wheels {
		b.WriteString(a.Package + "==" + a.Version + " --hash=sha256:" + a.SHA256 + "\n")
	}
	return []byte(b.String())
}
func (i installer) expectedFiles() map[string]artifact {
	files := map[string]artifact{}
	for _, a := range i.payload.profile.artifacts() {
		files[a.Target] = a
	}
	for n, b := range i.payload.sources {
		files[n] = artifact{Target: n, Bytes: int64(len(b)), SHA256: digestBytes(b)}
	}
	b := i.requirements()
	files[requirementsName] = artifact{Target: requirementsName, Bytes: int64(len(b)), SHA256: digestBytes(b)}
	return files
}
func (i installer) validateIncomplete(ctx context.Context, t *tree, r receipt, entries []entry) error {
	files := i.expectedFiles()
	allowed := map[string]bool{".installation.json.partial": true}
	for n := range files {
		allowed[n] = true
		allowed[path.Join(path.Dir(n), "."+path.Base(n)+".partial")] = true
		for d := path.Dir(n); d != "."; d = path.Dir(d) {
			allowed[d] = true
		}
	}
	for _, e := range entries {
		if r.Venv && (e.Name == "venv" || strings.HasPrefix(e.Name, "venv/")) {
			continue
		}
		if !allowed[e.Name] {
			return ErrConflict
		}
		if a, ok := files[e.Name]; ok {
			if e.Directory || e.Mode != 0644 {
				return ErrConflict
			}
			if err := t.hash(ctx, e.Name, a.Bytes, a.SHA256); err != nil {
				return err
			}
		}
	}
	return nil
}
func (i installer) checkPython(ctx context.Context, t *tree) error {
	if e := t.current(); e != nil {
		return e
	}
	b, e := i.run(ctx, command{pythonPath, []string{"-I", "-c", "import sys; print('%d.%d' % sys.version_info[:2])"}, 30 * time.Second})
	if e != nil {
		return e
	}
	if strings.TrimSpace(string(b)) != "3.12" {
		return ErrUnavailable
	}
	b, e = i.run(ctx, command{pythonPath, []string{"-I", "-c", "import importlib.util; print('yes' if importlib.util.find_spec('ensurepip') else 'no')"}, 30 * time.Second})
	if e != nil {
		return e
	}
	switch strings.TrimSpace(string(b)) {
	case "yes":
		return nil
	case "no":
		if e = i.free(t, 0); e != nil {
			return e
		}
		if _, e = i.run(ctx, command{"/usr/bin/apt-get", []string{"-o", "DPkg::Lock::Timeout=60", "--yes", "--no-install-recommends", "install", "python3.12-venv"}, 10 * time.Minute}); e != nil {
			return e
		}
		_, e = i.run(ctx, command{pythonPath, []string{"-I", "-c", "import ensurepip"}, 30 * time.Second})
		return e
	default:
		return ErrCommand
	}
}
func (i installer) install(ctx context.Context) (Result, error) {
	if ctx.Err() != nil {
		return Result{}, ErrCanceled
	}
	t, e := i.open(true)
	if e != nil {
		return Result{}, e
	}
	defer t.close()
	r := i.newReceipt()
	if t.created {
		if e = t.writeReceipt(r, true); e != nil {
			return Result{}, e
		}
	} else {
		r, e = t.readReceipt()
		if e != nil || !i.owned(r) {
			return Result{}, ErrConflict
		}
		// A crash while updating an owned receipt may leave this reserved
		// regular temporary file, even while the old state is still removed.
		if e = t.unlinkRegular(".installation.json.partial"); e != nil {
			return Result{}, e
		}
		if r.State == "removing" {
			return Result{}, ErrConflict
		}
		if r.State == "removed" {
			if e = i.verifyRemovedTree(ctx, t, r); e != nil {
				return Result{}, e
			}
			r = i.newReceipt()
			if e = t.writeReceipt(r, false); e != nil {
				return Result{}, e
			}
		}
		if r.State == "complete" {
			if e = i.verifyTree(ctx, t, r); e != nil {
				return Result{}, e
			}
			return Result{Status: "unchanged", DownloadBytes: i.payload.profile.downloadBytes()}, nil
		}
	}
	if r.Venv {
		if e = t.removeVenvAlias(); e != nil {
			return Result{}, e
		}
	}
	entries, e := t.inventory(ctx)
	if e != nil {
		return Result{}, e
	}
	if e = i.validateIncomplete(ctx, t, r, entries); e != nil {
		return Result{}, e
	}
	if e = i.checkPython(ctx, t); e != nil {
		return Result{}, e
	}
	for _, a := range i.payload.profile.artifacts() {
		e = t.publish(ctx, a.Target, a.Bytes, a.SHA256, func(w io.Writer) error {
			// Existing targets and fully verified temporary files do not need
			// this reservation or another download.
			if e := i.free(t, a.Bytes); e != nil {
				return e
			}
			if i.artifactSource != nil {
				return i.artifactSource(ctx, a, w)
			}
			return downloadTo(ctx, i.client, a, w)
		})
		if e != nil {
			return Result{}, e
		}
	}
	for n, b := range i.payload.sources {
		if e = t.publish(ctx, n, int64(len(b)), digestBytes(b), func(w io.Writer) error { _, e := w.Write(b); return e }); e != nil {
			return Result{}, e
		}
	}
	b := i.requirements()
	if e = t.publish(ctx, requirementsName, int64(len(b)), digestBytes(b), func(w io.Writer) error { _, e := w.Write(b); return e }); e != nil {
		return Result{}, e
	}
	if e = i.verifyBundle(ctx, t); e != nil {
		return Result{}, e
	}
	// Keep baseline space for the ownership update; the expansion budget is
	// checked after reclaiming only the recognized incomplete venv below.
	if e = i.free(t, 0); e != nil {
		return Result{}, e
	}
	if e = t.current(); e != nil {
		return Result{}, e
	}
	// Persist ownership of the incomplete venv before invoking Python. Its final
	// absolute path never changes, preserving generated console-script shebangs.
	r.Venv = true
	if e = t.writeReceipt(r, false); e != nil {
		return Result{}, e
	}
	entries, e = t.inventory(ctx)
	if e != nil {
		return Result{}, e
	}
	if e = t.removeEntries(ctx, entries, "venv"); e != nil {
		return Result{}, e
	}
	if e = i.free(t, venvWriteHeadroom); e != nil {
		return Result{}, e
	}
	if _, e = i.run(ctx, command{pythonPath, []string{"-I", "-c", pythonModuleRunner, "venv", "--copies", i.root + "/venv"}, 3 * time.Minute}); e != nil {
		return Result{}, e
	}
	if e = t.current(); e != nil {
		return Result{}, e
	}
	if e = t.removeVenvAlias(); e != nil {
		return Result{}, e
	}
	if _, e = i.run(ctx, command{i.root + "/venv/bin/python", []string{"-I", "-c", pythonModuleRunner, "pip", "--isolated", "--disable-pip-version-check", "--no-cache-dir", "install", "--no-index", "--no-deps", "--only-binary=:all:", "--require-hashes", "--find-links", i.root + "/wheels", "-r", i.root + "/" + requirementsName}, 10 * time.Minute}); e != nil {
		return Result{}, e
	}
	if e = t.readableVenv(ctx); e != nil {
		return Result{}, e
	}
	if e = i.verifyVersions(ctx, t); e != nil {
		return Result{}, e
	}
	r.Inventory, e = t.inventory(ctx)
	if e != nil {
		return Result{}, e
	}
	if e = i.validateIncomplete(ctx, t, r, r.Inventory); e != nil {
		return Result{}, e
	}
	if e = i.free(t, 0); e != nil {
		return Result{}, e
	}
	r.State = "complete"
	if e = t.current(); e != nil {
		return Result{}, e
	}
	if e = t.writeReceipt(r, false); e != nil {
		return Result{}, e
	}
	return Result{Status: "installed", DownloadBytes: i.payload.profile.downloadBytes()}, nil
}
func (i installer) verify(ctx context.Context) error {
	t, e := i.open(false)
	if e != nil {
		if errors.Is(e, os.ErrNotExist) {
			return ErrVerify
		}
		return e
	}
	defer t.close()
	r, e := t.readReceipt()
	if e != nil || !i.owned(r) || r.State != "complete" {
		return ErrVerify
	}
	return i.verifyTree(ctx, t, r)
}
func (i installer) verifyTree(ctx context.Context, t *tree, r receipt) error {
	if !i.owned(r) || r.State != "complete" || !r.Venv || len(r.Inventory) == 0 {
		return ErrVerify
	}
	if e := t.current(); e != nil {
		return e
	}
	entries, e := t.inventory(ctx)
	if e != nil {
		return e
	}
	if !reflect.DeepEqual(entries, r.Inventory) {
		return ErrVerify
	}
	for n, a := range i.expectedFiles() {
		if e = t.hash(ctx, n, a.Bytes, a.SHA256); e != nil {
			return e
		}
	}
	if e = i.verifyBundle(ctx, t); e != nil {
		return e
	}
	return i.verifyVersions(ctx, t)
}
func (i installer) verifyVersions(ctx context.Context, t *tree) error {
	if e := t.current(); e != nil {
		return e
	}
	f, e := t.regular("venv/bin/python")
	if e != nil {
		return ErrVerify
	}
	f.Close()
	expected := map[string]string{}
	names := make([]string, 0, len(i.payload.profile.Wheels))
	for _, a := range i.payload.profile.Wheels {
		n := canonicalPackage(a.Package)
		expected[n] = a.Version
		names = append(names, n)
	}
	sort.Strings(names)
	args := []string{"-I", "-c", "import importlib.metadata as m, json, sys; assert sys.version_info[:2] == (3, 12); assert sys.prefix == sys.argv[1]; print(json.dumps({n:m.version(n) for n in sys.argv[2:]}))", i.root + "/venv"}
	args = append(args, names...)
	b, e := i.run(ctx, command{i.root + "/venv/bin/python", args, 2 * time.Minute})
	if e != nil {
		return e
	}
	var actual map[string]string
	dec := json.NewDecoder(bytes.NewReader(b))
	if dec.Decode(&actual) != nil || dec.Decode(new(any)) != io.EOF || !reflect.DeepEqual(actual, expected) {
		return ErrVerify
	}
	return nil
}
func (i installer) verifyBundle(ctx context.Context, t *tree) error {
	var files []artifact
	for _, a := range i.payload.profile.ModelFiles {
		if strings.HasPrefix(a.Target, "models/ViT-B-16-SigLIP2/") {
			files = append(files, a)
		}
	}
	sort.Slice(files, func(a, b int) bool { return files[a].Filename < files[b].Filename })
	if len(files) != 4 {
		return ErrProfile
	}
	h := sha256.New()
	_, _ = io.WriteString(h, "carlina-openclip-model-config-bundle-v1\x00")
	_, _ = h.Write(binary.BigEndian.AppendUint16(nil, uint16(len(files))))
	for _, a := range files {
		if ctx.Err() != nil {
			return ErrCanceled
		}
		f, e := t.regular(a.Target)
		if e != nil {
			return ErrVerify
		}
		_, _ = h.Write(binary.BigEndian.AppendUint16(nil, uint16(len(a.Filename))))
		_, _ = io.WriteString(h, a.Filename)
		_, _ = h.Write(binary.BigEndian.AppendUint64(nil, uint64(a.Bytes)))
		n, e := io.Copy(h, io.LimitReader(contextReader{ctx, f}, a.Bytes+1))
		f.Close()
		if e != nil || n != a.Bytes {
			if ctx.Err() != nil {
				return ErrCanceled
			}
			return ErrVerify
		}
	}
	if hex.EncodeToString(h.Sum(nil)) != i.payload.profile.ModelConfigSHA256 {
		return ErrVerify
	}
	return nil
}
func (t *tree) removeVenvAlias() error {
	dir, e := t.open("venv", unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if errors.Is(e, unix.ENOENT) {
		return nil
	}
	if e != nil {
		return ErrConflict
	}
	defer dir.Close()
	var s unix.Stat_t
	e = unix.Fstatat(int(dir.Fd()), "lib64", &s, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(e, unix.ENOENT) {
		return nil
	}
	if e != nil {
		return ErrConflict
	}
	if s.Mode&unix.S_IFMT != unix.S_IFLNK {
		return nil
	}
	b := make([]byte, 16)
	n, e := unix.Readlinkat(int(dir.Fd()), "lib64", b)
	if e != nil || string(b[:n]) != "lib" || s.Uid != t.uid {
		return ErrConflict
	}
	if unix.Unlinkat(int(dir.Fd()), "lib64", 0) != nil {
		return ErrFilesystem
	}
	return nil
}
func (t *tree) readableVenv(ctx context.Context) error {
	entries, e := t.inventory(ctx)
	if e != nil {
		return e
	}
	for _, item := range entries {
		if item.Name != "venv" && !strings.HasPrefix(item.Name, "venv/") {
			continue
		}
		f, e := t.open(item.Name, unix.O_RDONLY, 0)
		if e != nil {
			return ErrConflict
		}
		mode := os.FileMode(0644) | os.FileMode(item.Mode&0111)
		if item.Directory {
			mode = 0755
		}
		e = f.Chmod(mode)
		if e == nil {
			e = f.Sync()
		}
		f.Close()
		if e != nil {
			return ErrFilesystem
		}
	}
	return nil
}

// verifyRemoved checks absence or the exact retained ownership-only state.
func (i installer) verifyRemoved(ctx context.Context) error {
	if ctx.Err() != nil {
		return ErrCanceled
	}
	t, e := i.open(false)
	if errors.Is(e, os.ErrNotExist) {
		return nil
	}
	if e != nil {
		return e
	}
	defer t.close()
	r, e := t.readReceipt()
	if e != nil {
		return ErrVerify
	}
	return i.verifyRemovedTree(ctx, t, r)
}
func (i installer) verifyRemovedTree(ctx context.Context, t *tree, r receipt) error {
	if ctx.Err() != nil {
		return ErrCanceled
	}
	if !i.owned(r) || r.State != "removed" || r.Venv || r.Inventory != nil {
		return ErrVerify
	}
	if e := t.current(); e != nil {
		return e
	}
	marker, e := t.regular(markerName)
	if e != nil {
		return ErrVerify
	}
	info, e := marker.Stat()
	marker.Close()
	if e != nil || info.Mode().Perm() != 0644 {
		return ErrVerify
	}
	entries, e := t.inventory(ctx)
	if e != nil {
		return e
	}
	if len(entries) != 0 {
		return ErrConflict
	}
	return nil
}
func (i installer) remove(ctx context.Context) error {
	if ctx.Err() != nil {
		return ErrCanceled
	}
	t, e := i.open(false)
	if errors.Is(e, os.ErrNotExist) {
		return nil
	}
	if e != nil {
		return e
	}
	defer t.close()
	r, e := t.readReceipt()
	if e != nil || !i.owned(r) {
		return ErrConflict
	}
	if e = t.unlinkRegular(".installation.json.partial"); e != nil {
		return e
	}
	if r.State == "removed" {
		return i.verifyRemovedTree(ctx, t, r)
	}
	if r.State == "incomplete" && r.Venv {
		if e = t.removeVenvAlias(); e != nil {
			return e
		}
	}
	entries, e := t.inventory(ctx)
	if e != nil {
		return e
	}
	if r.State == "removing" {
		expected := map[string]entry{}
		for _, item := range r.Inventory {
			expected[item.Name] = item
		}
		for _, item := range entries {
			if want, ok := expected[item.Name]; !ok || want != item {
				return ErrConflict
			}
		}
	} else {
		if r.State == "complete" {
			if !r.Venv || !reflect.DeepEqual(entries, r.Inventory) {
				return ErrConflict
			}
		} else if e = i.validateIncomplete(ctx, t, r, entries); e != nil {
			return e
		}
		r.State = "removing"
		r.Inventory = entries
		if e = t.writeReceipt(r, false); e != nil {
			return e
		}
	}
	if e = t.current(); e != nil {
		return e
	}
	if e = t.removeEntries(ctx, entries, ""); e != nil {
		return e
	}
	// Keep ownership metadata after the last child is removed. A crash before
	// this atomic update leaves the old removing receipt and a valid subset;
	// a crash afterward leaves the exact removed state. Neither loses ownership.
	if e = t.current(); e != nil {
		return e
	}
	remaining, e := t.inventory(ctx)
	if e != nil {
		return e
	}
	if len(remaining) != 0 {
		return ErrConflict
	}
	r.State = "removed"
	r.Venv = false
	r.Inventory = nil
	if e = t.writeReceipt(r, false); e != nil {
		return e
	}
	return i.verifyRemovedTree(ctx, t, r)
}
