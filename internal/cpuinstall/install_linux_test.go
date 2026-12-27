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
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type fixture struct {
	i            installer
	data         map[string][]byte
	requests     int
	commands     []command
	failDownload int
	failPip      bool
	ensurePip    bool
	aptCalls     int
	venvCalls    int
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	base := t.TempDir()
	if e := os.Chmod(base, 0700); e != nil {
		t.Fatal(e)
	}
	f := &fixture{data: map[string][]byte{}, ensurePip: true}
	p := profile{Version: 1, Profile: profileName, Python: "3.12", ModelRevision: "sha256:" + strings.Repeat("0", 64)}
	add := func(name, target, body string) artifact {
		raw := []byte(body)
		a := artifact{Filename: name, Target: target, Bytes: int64(len(raw)), SHA256: digestBytes(raw), URL: "https://files.pythonhosted.org/test/" + name}
		f.data[a.URL] = raw
		return a
	}
	wheel := add("example-1.0-py3-none-any.whl", "wheels/example-1.0-py3-none-any.whl", "fake wheel")
	wheel.Package = "example"
	wheel.Version = "1.0"
	p.Wheels = []artifact{wheel}
	names := []string{"open_clip_config.json", "special_tokens_map.json", "tokenizer.json", "tokenizer_config.json"}
	h := sha256.New()
	_, _ = h.Write([]byte("carlina-openclip-model-config-bundle-v1\x00"))
	_, _ = h.Write(binary.BigEndian.AppendUint16(nil, 4))
	for _, name := range names {
		a := add(name, "models/ViT-B-16-SigLIP2/"+name, `{"fixture":"`+name+`"}`)
		p.ModelFiles = append(p.ModelFiles, a)
		_, _ = h.Write(binary.BigEndian.AppendUint16(nil, uint16(len(name))))
		_, _ = h.Write([]byte(name))
		_, _ = h.Write(binary.BigEndian.AppendUint64(nil, uint64(a.Bytes)))
		_, _ = h.Write(f.data[a.URL])
	}
	p.ModelConfigSHA256 = hex.EncodeToString(h.Sum(nil))
	p.ModelFiles = append(p.ModelFiles, add("open_clip_model.safetensors", "models/ViT-B-16-SigLIP2.safetensors", "fake checkpoint"))
	sources := map[string][]byte{"service/carlina_openclip/__init__.py": []byte("# fixture\n"), "service/carlina_openclip/server.py": []byte("print('fixture')\n")}
	f.i = installer{root: filepath.Join(base, "payload"), payload: payload{p, digestBytes([]byte("fixture manifest")), digestSources(sources), sources}, free: func(*tree, int64) error { return nil }}
	f.i.open = func(create bool) (*tree, error) {
		parent, e := unix.Open(base, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if e != nil {
			return nil, ErrFilesystem
		}
		if e = secureDirectory(parent, uint32(os.Geteuid())); e != nil {
			unix.Close(parent)
			return nil, e
		}
		return openTreeAt(parent, "payload", f.i.root, uint32(os.Geteuid()), create)
	}
	f.i.client = downloadClient()
	f.i.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		f.requests++
		if f.failDownload > 0 && f.requests == f.failDownload {
			return nil, errors.New("private URL must not escape")
		}
		b, ok := f.data[req.URL.String()]
		if !ok {
			return nil, errors.New("unexpected URL")
		}
		return &http.Response{StatusCode: 200, ContentLength: int64(len(b)), Body: io.NopCloser(bytes.NewReader(b)), Header: http.Header{}}, nil
	})
	f.i.run = func(ctx context.Context, c command) ([]byte, error) {
		if ctx.Err() != nil {
			return nil, ErrCanceled
		}
		f.commands = append(f.commands, c)
		switch {
		case c.path == pythonPath && slices.Contains(c.args, "import sys; print('%d.%d' % sys.version_info[:2])"):
			return []byte("3.12\n"), nil
		case c.path == pythonPath && len(c.args) > 2 && strings.Contains(c.args[2], "find_spec"):
			if f.ensurePip {
				return []byte("yes\n"), nil
			}
			return []byte("no\n"), nil
		case c.path == "/usr/bin/apt-get":
			f.aptCalls++
			f.ensurePip = true
			return nil, nil
		case slices.Contains(c.args, "import ensurepip"):
			return nil, nil
		case slices.Contains(c.args, "venv"):
			f.venvCalls++
			if c.args[len(c.args)-1] != f.i.root+"/venv" {
				t.Error("venv path changed")
			}
			if e := os.MkdirAll(f.i.root+"/venv/bin", 0755); e != nil {
				return nil, e
			}
			if e := os.MkdirAll(f.i.root+"/venv/lib", 0755); e != nil {
				return nil, e
			}
			if e := os.WriteFile(f.i.root+"/venv/bin/python", []byte("fixture Python"), 0755); e != nil {
				return nil, e
			}
			if e := os.WriteFile(f.i.root+"/venv/bin/example", []byte("#!"+f.i.root+"/venv/bin/python\n"), 0755); e != nil {
				return nil, e
			}
			if e := os.Symlink("lib", f.i.root+"/venv/lib64"); e != nil {
				return nil, e
			}
			return nil, nil
		case slices.Contains(c.args, "pip"):
			if f.failPip {
				return nil, ErrCommand
			}
			if e := os.WriteFile(f.i.root+"/venv/lib/installed", []byte("example 1.0\n"), 0644); e != nil {
				return nil, e
			}
			return nil, nil
		case c.path == f.i.root+"/venv/bin/python":
			versions := map[string]string{}
			for _, a := range f.i.payload.profile.Wheels {
				versions[canonicalPackage(a.Package)] = a.Version
			}
			return json.Marshal(versions)
		default:
			return nil, ErrCommand
		}
	}
	return f
}
func mustInstall(t *testing.T, f *fixture) Result {
	t.Helper()
	r, e := f.i.install(context.Background())
	if e != nil {
		t.Fatalf("install: %v", e)
	}
	return r
}
func TestInstallRerunVerifyAndRemove(t *testing.T) {
	f := newFixture(t)
	key := filepath.Join(filepath.Dir(f.i.root), "outside-api.key")
	secret := []byte(strings.Repeat("k", 48))
	if e := os.WriteFile(key, secret, 0600); e != nil {
		t.Fatal(e)
	}
	first := mustInstall(t, f)
	if first.Status != "installed" || first.DownloadBytes != f.i.payload.profile.downloadBytes() {
		t.Fatal(first)
	}
	requests := f.requests
	commands := len(f.commands)
	second := mustInstall(t, f)
	if second.Status != "unchanged" || f.requests != requests || f.venvCalls != 1 || len(f.commands) != commands+1 {
		t.Fatal("rerun did extra work")
	}
	if e := f.i.verify(context.Background()); e != nil {
		t.Fatal(e)
	}
	b, e := os.ReadFile(f.i.root + "/venv/bin/example")
	if e != nil || !bytes.HasPrefix(b, []byte("#!"+f.i.root+"/venv/bin/python")) {
		t.Fatal("unstable shebang")
	}
	if _, e = os.Lstat(f.i.root + "/venv/lib64"); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("venv alias retained")
	}
	if e = f.i.remove(context.Background()); e != nil {
		t.Fatal(e)
	}
	assertRemovedReceipt(t, f)
	if e = f.i.remove(context.Background()); e != nil {
		t.Fatal(e)
	}
	b, e = os.ReadFile(key)
	if e != nil || !bytes.Equal(b, secret) {
		t.Fatal("outside key changed")
	}
}
func TestInterruptedDownloadResumesVerifiedArtifacts(t *testing.T) {
	f := newFixture(t)
	f.failDownload = 2
	if _, e := f.i.install(context.Background()); e != ErrDownload {
		t.Fatal(e)
	}
	wheel := f.i.payload.profile.Wheels[0]
	before, e := os.Stat(filepath.Join(f.i.root, wheel.Target))
	if e != nil {
		t.Fatal(e)
	}
	f.failDownload = 0
	mustInstall(t, f)
	after, e := os.Stat(filepath.Join(f.i.root, wheel.Target))
	if e != nil {
		t.Fatal(e)
	}
	if !before.ModTime().Equal(after.ModTime()) || f.requests != len(f.i.payload.profile.artifacts())+1 {
		t.Fatal("verified artifact downloaded again")
	}
}
func TestInterruptedVenvRecreatesOnlyOwnedVenv(t *testing.T) {
	f := newFixture(t)
	f.failPip = true
	if _, e := f.i.install(context.Background()); e != ErrCommand {
		t.Fatal(e)
	}
	if e := os.WriteFile(f.i.root+"/venv/interrupted", []byte("partial"), 0600); e != nil {
		t.Fatal(e)
	}
	downloads := f.requests
	f.failPip = false
	mustInstall(t, f)
	if f.requests != downloads || f.venvCalls != 2 {
		t.Fatal("wrong resume work")
	}
	if _, e := os.Lstat(f.i.root + "/venv/interrupted"); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("partial venv retained")
	}
}
func TestUnknownAndSymlinkRootsArePreserved(t *testing.T) {
	for _, kind := range []string{"directory", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			outside := filepath.Join(filepath.Dir(f.i.root), "unrelated")
			if e := os.Mkdir(outside, 0755); e != nil {
				t.Fatal(e)
			}
			if kind == "directory" {
				if e := os.Mkdir(f.i.root, 0755); e != nil {
					t.Fatal(e)
				}
			} else if e := os.Symlink(outside, f.i.root); e != nil {
				t.Fatal(e)
			}
			if _, e := f.i.install(context.Background()); e != ErrConflict {
				t.Fatal(e)
			}
			if e := f.i.remove(context.Background()); e != ErrConflict {
				t.Fatal(e)
			}
			if _, e := os.Lstat(f.i.root); e != nil {
				t.Fatal("unknown root removed")
			}
			if f.requests != 0 || len(f.commands) != 0 {
				t.Fatal("work before ownership")
			}
		})
	}
}
func TestCompletePayloadConflictAndSourceDriftArePreserved(t *testing.T) {
	for _, kind := range []string{"unknown", "source", "artifact", "source-digest", "symlink", "version"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			mustInstall(t, f)
			downloads := f.requests
			switch kind {
			case "unknown":
				if e := os.WriteFile(f.i.root+"/unrelated", []byte("keep"), 0600); e != nil {
					t.Fatal(e)
				}
			case "source":
				if e := os.WriteFile(f.i.root+"/service/carlina_openclip/server.py", []byte("changed"), 0644); e != nil {
					t.Fatal(e)
				}
			case "artifact":
				a := f.i.payload.profile.ModelFiles[4]
				if e := os.WriteFile(filepath.Join(f.i.root, a.Target), []byte("wrongcheckpoint"), 0644); e != nil {
					t.Fatal(e)
				}
			case "source-digest":
				f.i.payload.sourceDigest = digestBytes([]byte("new embedded source"))
			case "symlink":
				a := f.i.payload.profile.ModelFiles[4]
				name := filepath.Join(f.i.root, a.Target)
				if e := os.Remove(name); e != nil {
					t.Fatal(e)
				}
				if e := os.Symlink("/etc/passwd", name); e != nil {
					t.Fatal(e)
				}
			case "version":
				original := f.i.run
				f.i.run = func(ctx context.Context, c command) ([]byte, error) {
					if c.path == f.i.root+"/venv/bin/python" {
						return []byte(`{"example":"2.0"}`), nil
					}
					return original(ctx, c)
				}
			}
			if e := f.i.verify(context.Background()); e == nil {
				t.Fatal("conflict verified")
			}
			if _, e := f.i.install(context.Background()); e == nil {
				t.Fatal("conflict silently replaced")
			}
			if _, e := os.Lstat(f.i.root); e != nil {
				t.Fatal("failed verify removed payload")
			}
			if f.requests != downloads {
				t.Fatal("conflict caused downloads")
			}
		})
	}
}
func TestUnknownRemovalEntryIsPreserved(t *testing.T) {
	f := newFixture(t)
	mustInstall(t, f)
	name := f.i.root + "/venv/unrelated"
	if e := os.WriteFile(name, []byte("keep"), 0600); e != nil {
		t.Fatal(e)
	}
	if e := f.i.remove(context.Background()); e != ErrConflict {
		t.Fatal(e)
	}
	if _, e := os.Stat(name); e != nil {
		t.Fatal("unknown content removed")
	}
}
func TestIncompleteVenvLinkCannotEscapeRoot(t *testing.T) {
	f := newFixture(t)
	f.failPip = true
	if _, e := f.i.install(context.Background()); e != ErrCommand {
		t.Fatal(e)
	}
	// Replace only the fake owned incomplete venv with a link to an unrelated
	// directory containing the otherwise recognized lib64 alias.
	tree, e := f.i.open(false)
	if e != nil {
		t.Fatal(e)
	}
	entries, e := tree.inventory(context.Background())
	if e != nil {
		tree.close()
		t.Fatal(e)
	}
	if e = tree.removeEntries(context.Background(), entries, "venv"); e != nil {
		tree.close()
		t.Fatal(e)
	}
	tree.close()
	outside := filepath.Join(filepath.Dir(f.i.root), "outside")
	if e = os.Mkdir(outside, 0755); e != nil {
		t.Fatal(e)
	}
	if e = os.Symlink("lib", outside+"/lib64"); e != nil {
		t.Fatal(e)
	}
	if e = os.Symlink(outside, f.i.root+"/venv"); e != nil {
		t.Fatal(e)
	}
	if _, e = f.i.install(context.Background()); e != ErrConflict {
		t.Fatal(e)
	}
	if _, e = os.Lstat(outside + "/lib64"); e != nil {
		t.Fatal("outside alias removed")
	}
}
func TestRemovalCanResumeRecordedSubset(t *testing.T) {
	f := newFixture(t)
	mustInstall(t, f)
	tree, e := f.i.open(false)
	if e != nil {
		t.Fatal(e)
	}
	r, e := tree.readReceipt()
	if e != nil {
		tree.close()
		t.Fatal(e)
	}
	r.State = "removing"
	if e = tree.writeReceipt(r, false); e != nil {
		tree.close()
		t.Fatal(e)
	}
	if e = unix.Unlinkat(tree.fd, "venv/bin/example", 0); e != nil {
		tree.close()
		t.Fatal(e)
	}
	tree.close()
	if e = f.i.remove(context.Background()); e != nil {
		t.Fatal(e)
	}
}
func TestCancelledInstallDoesNotCreateRoot(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, e := f.i.install(ctx); e != ErrCanceled {
		t.Fatal(e)
	}
	if _, e := os.Lstat(f.i.root); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("canceled write")
	}
}
func TestSpaceFailurePreservesOwnIncompleteMarker(t *testing.T) {
	f := newFixture(t)
	f.i.free = func(*tree, int64) error { return ErrSpace }
	if _, e := f.i.install(context.Background()); e != ErrSpace {
		t.Fatal(e)
	}
	tree, e := f.i.open(false)
	if e != nil {
		t.Fatal(e)
	}
	defer tree.close()
	r, e := tree.readReceipt()
	if e != nil || r.State != "incomplete" || f.requests != 0 {
		t.Fatal("bad refusal")
	}
}
func TestPipIsOfflineHashedAndCommandsAreBounded(t *testing.T) {
	f := newFixture(t)
	f.ensurePip = false
	mustInstall(t, f)
	if f.aptCalls != 1 {
		t.Fatal("missing precise venv prerequisite")
	}
	var pip, apt command
	for _, c := range f.commands {
		if c.timeout <= 0 || c.timeout > 10*time.Minute {
			t.Fatal("unbounded command")
		}
		if slices.Contains(c.args, "pip") {
			pip = c
		}
		if c.path == "/usr/bin/apt-get" {
			apt = c
		}
	}
	expected := []string{"-o", "DPkg::Lock::Timeout=60", "--yes", "--no-install-recommends", "install", "python3.12-venv"}
	if !reflect.DeepEqual(apt.args, expected) {
		t.Fatal("broad apt invocation")
	}
	for _, arg := range []string{"--isolated", "--no-index", "--no-deps", "--only-binary=:all:", "--require-hashes", "--find-links", f.i.root + "/wheels", f.i.root + "/" + requirementsName} {
		if !slices.Contains(pip.args, arg) {
			t.Fatalf("pip argument missing: %s", arg)
		}
	}
	if pip.path != f.i.root+"/venv/bin/python" || !slices.Contains(pip.args, pythonModuleRunner) {
		t.Fatal("pip path or child umask")
	}
	b, e := os.ReadFile(f.i.root + "/" + requirementsName)
	if e != nil {
		t.Fatal(e)
	}
	a := f.i.payload.profile.Wheels[0]
	if string(b) != a.Package+"=="+a.Version+" --hash=sha256:"+a.SHA256+"\n" {
		t.Fatal("requirements unpinned")
	}
}
func TestPayloadDirectoriesCannotBeSymlinked(t *testing.T) {
	f := newFixture(t)
	f.failDownload = 1
	if _, e := f.i.install(context.Background()); e != ErrDownload {
		t.Fatal(e)
	}
	// The initial artifact creates an empty own cache directory before failure.
	if e := os.Remove(f.i.root + "/wheels"); e != nil {
		t.Fatal(e)
	}
	outside := t.TempDir()
	if e := os.Symlink(outside, f.i.root+"/wheels"); e != nil {
		t.Fatal(e)
	}
	f.failDownload = 0
	if _, e := f.i.install(context.Background()); e != ErrConflict {
		t.Fatal(e)
	}
	names, e := os.ReadDir(outside)
	if e != nil || len(names) != 0 {
		t.Fatal("write escaped root")
	}
}
func TestPublicationDoesNotReplaceConflict(t *testing.T) {
	f := newFixture(t)
	tree, e := f.i.open(true)
	if e != nil {
		t.Fatal(e)
	}
	defer tree.close()
	a := f.i.payload.profile.Wheels[0]
	if e = tree.mkdir(path.Dir(a.Target)); e != nil {
		t.Fatal(e)
	}
	name := filepath.Join(f.i.root, a.Target)
	original := []byte("keep")
	if e = os.WriteFile(name, original, 0644); e != nil {
		t.Fatal(e)
	}
	called := false
	e = tree.publish(context.Background(), a.Target, a.Bytes, a.SHA256, func(io.Writer) error { called = true; return nil })
	if e != ErrConflict || called {
		t.Fatal("conflict overwritten")
	}
	b, e := os.ReadFile(name)
	if e != nil || !bytes.Equal(b, original) {
		t.Fatal("conflict changed")
	}
}
func TestCurrentDescriptorDetectsRootReplacement(t *testing.T) {
	f := newFixture(t)
	tree, e := f.i.open(true)
	if e != nil {
		t.Fatal(e)
	}
	defer tree.close()
	if e = os.Rename(f.i.root, f.i.root+"-retained"); e != nil {
		t.Fatal(e)
	}
	if e = os.Mkdir(f.i.root, 0755); e != nil {
		t.Fatal(e)
	}
	if e = tree.current(); e != ErrConflict {
		t.Fatal("replacement root accepted")
	}
}

func TestInterruptedVerifiedTemporaryArtifactIsReused(t *testing.T) {
	f := newFixture(t)
	tree, e := f.i.open(true)
	if e != nil {
		t.Fatal(e)
	}
	defer tree.close()
	a := f.i.payload.profile.Wheels[0]
	if e = tree.mkdir(path.Dir(a.Target)); e != nil {
		t.Fatal(e)
	}
	temp := filepath.Join(f.i.root, path.Dir(a.Target), "."+a.Filename+".partial")
	if e = os.WriteFile(temp, f.data[a.URL], 0644); e != nil {
		t.Fatal(e)
	}
	called := false
	if e = tree.publish(context.Background(), a.Target, a.Bytes, a.SHA256, func(io.Writer) error { called = true; return ErrDownload }); e != nil || called {
		t.Fatal("verified temporary artifact not reused", e)
	}
	if e = tree.hash(context.Background(), a.Target, a.Bytes, a.SHA256); e != nil {
		t.Fatal(e)
	}
}
func TestIncompleteOwnRootCanBeRemoved(t *testing.T) {
	f := newFixture(t)
	f.failDownload = 2
	if _, e := f.i.install(context.Background()); e != ErrDownload {
		t.Fatal(e)
	}
	if e := f.i.remove(context.Background()); e != nil {
		t.Fatal(e)
	}
	assertRemovedReceipt(t, f)
}
func TestUnknownInternalErrorsAreRedacted(t *testing.T) {
	if e := closedError(errors.New("secret URL or command output")); e != ErrFilesystem {
		t.Fatal("unredacted error")
	}
}
