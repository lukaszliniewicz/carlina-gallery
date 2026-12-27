//go:build linux && amd64

package media

import (
	"bytes"
	"context"
	"debug/elf"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/iccprofile"
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimecontract"
	"golang.org/x/sys/unix"
)

type artifactFixture struct {
	root            string
	prefix          string
	opts            RuntimeArtifactOptions
	config          artifactCaptureConfig
	dependency      string
	otherDependency string
	privateBinary   string
	privateLibrary  string
	plugin          string
	resolution      []string
	calls           int
}

// This is a non-executable ELF header, parsed with debug/elf but never run.
// The loader seam reports fixture paths instead of invoking native software.
func artifactFixtureELF(marker byte) []byte {
	data := make([]byte, 65)
	copy(data, []byte{0x7f, 'E', 'L', 'F', 2, 1, 1})
	binary.LittleEndian.PutUint16(data[16:], 3)
	binary.LittleEndian.PutUint16(data[18:], 62)
	binary.LittleEndian.PutUint32(data[20:], 1)
	binary.LittleEndian.PutUint16(data[52:], 64)
	binary.LittleEndian.PutUint16(data[54:], 56)
	binary.LittleEndian.PutUint16(data[58:], 64)
	data[64] = marker
	return data
}

func artifactWrite(t *testing.T, path string, contents []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, contents, 0644); err != nil {
		t.Fatal(err)
	}
}

func newArtifactFixture(t *testing.T) *artifactFixture {
	t.Helper()
	f := &artifactFixture{root: t.TempDir()}
	f.prefix = filepath.Join(f.root, "private", "prefix")
	bin := filepath.Join(f.prefix, runtimecontract.MediaStackIdentity, "bin")
	f.opts = RuntimeArtifactOptions{
		VIPSCommand:               filepath.Join(bin, "carlina-vips"),
		VIPSHeaderCommand:         filepath.Join(bin, "carlina-vipsheader"),
		LibRawCapabilitiesCommand: filepath.Join(bin, "carlina-libraw-capabilities"),
		ICCProfile:                filepath.Join(f.root, "profile.icc"),
	}
	for _, path := range []string{f.opts.VIPSCommand, f.opts.VIPSHeaderCommand} {
		script, err := os.ReadFile(filepath.Join("..", "..", "scripts", filepath.Base(path)))
		if err != nil {
			t.Fatal(err)
		}
		artifactWrite(t, path, script)
	}
	artifactWrite(t, f.opts.LibRawCapabilitiesCommand, artifactFixtureELF(8))
	f.privateBinary = filepath.Join(bin, "vips")
	f.privateLibrary = filepath.Join(f.prefix, "libraw-0.22.2", "lib", "x86_64-linux-gnu", "libraw.so")
	artifactWrite(t, f.privateBinary, artifactFixtureELF(1))
	artifactWrite(t, f.privateLibrary, artifactFixtureELF(2))
	artifactWrite(t, filepath.Join(f.prefix, "libjxl-0.12.0", "usr", "lib", "x86_64-linux-gnu", "libjxl.so"), artifactFixtureELF(3))
	profile := make([]byte, 128)
	binary.BigEndian.PutUint32(profile, 128)
	copy(profile[36:], "acsp")
	artifactWrite(t, f.opts.ICCProfile, profile)
	f.config = defaultArtifactCaptureConfig()
	f.config.systemRoot = filepath.Join(f.root, "system")
	for _, path := range []string{artifactLoader, "/usr/bin/env", "/usr/bin/bash", "/usr/bin/dirname"} {
		artifactWrite(t, filepath.Join(f.config.systemRoot, path), artifactFixtureELF(4))
	}
	f.dependency = filepath.Join(f.config.systemRoot, "usr/lib/x86_64-linux-gnu/libbase.so")
	f.otherDependency = filepath.Join(f.config.systemRoot, "usr/lib/x86_64-linux-gnu/libother.so")
	artifactWrite(t, f.dependency, artifactFixtureELF(5))
	artifactWrite(t, f.otherDependency, artifactFixtureELF(6))
	f.plugin = filepath.Join(f.config.systemRoot, artifactPluginDirs[0], "fixture.so")
	artifactWrite(t, f.plugin, artifactFixtureELF(7))
	f.resolution = []string{f.dependency, f.otherDependency}
	f.config.run = func(ctx context.Context, loader string, args, env []string) ([]byte, error) {
		f.calls++
		if loader != filepath.Join(f.config.systemRoot, artifactLoader) || len(args) != 2 || args[0] != "--list" || !filepath.IsAbs(args[1]) {
			t.Fatalf("unexpected fixed loader invocation")
		}
		expected := append(nativeRuntimeEnvironment(), "LD_LIBRARY_PATH="+strings.Join([]string{
			filepath.Join(f.prefix, runtimecontract.MediaStackIdentity, "lib/x86_64-linux-gnu"),
			filepath.Join(f.prefix, "libraw-0.22.2/lib/x86_64-linux-gnu"),
			filepath.Join(f.prefix, "libjxl-0.12.0/usr/lib/x86_64-linux-gnu"),
		}, ":"))
		if !reflect.DeepEqual(env, expected) {
			t.Fatalf("resolver environment differs from fixed policy")
		}
		var output strings.Builder
		output.WriteString("\tlinux-vdso.so.1 (0x1234)\n")
		for index, path := range f.resolution {
			output.WriteString("\tlib")
			output.WriteByte(byte('a' + index))
			output.WriteString(".so => " + path + " (0x1234)\n")
		}
		output.WriteString("\t" + filepath.Join(f.config.systemRoot, artifactLoader) + " (0xabcd)\n")
		return []byte(output.String()), ctx.Err()
	}
	return f
}

func (f *artifactFixture) digest(t *testing.T) string {
	t.Helper()
	digest, err := captureRuntimeArtifacts(context.Background(), f.opts, f.config)
	if err != nil {
		t.Fatalf("capture refused fixture: %v", err)
	}
	if len(digest) != 64 {
		t.Fatalf("digest length = %d", len(digest))
	}
	return digest
}

func TestRuntimeArtifactProofBindsRuntimeInputs(t *testing.T) {
	changes := map[string]func(*testing.T, *artifactFixture){
		"private binary":    func(t *testing.T, f *artifactFixture) { artifactWrite(t, f.privateBinary, artifactFixtureELF(11)) },
		"private library":   func(t *testing.T, f *artifactFixture) { artifactWrite(t, f.privateLibrary, artifactFixtureELF(12)) },
		"system dependency": func(t *testing.T, f *artifactFixture) { artifactWrite(t, f.dependency, artifactFixtureELF(13)) },
		"ICC trailing bytes": func(t *testing.T, f *artifactFixture) {
			profile, err := os.ReadFile(f.opts.ICCProfile)
			if err != nil {
				t.Fatal(err)
			}
			artifactWrite(t, f.opts.ICCProfile, append(profile, byte(1)))
		},
		"plugin inventory": func(t *testing.T, f *artifactFixture) {
			artifactWrite(t, filepath.Join(filepath.Dir(f.plugin), "additional.so"), artifactFixtureELF(14))
		},
		"resolution order": func(_ *testing.T, f *artifactFixture) {
			f.resolution[0], f.resolution[1] = f.resolution[1], f.resolution[0]
		},
		"resolution choice": func(_ *testing.T, f *artifactFixture) { f.resolution = f.resolution[:1] },
		"file mode": func(t *testing.T, f *artifactFixture) {
			if err := os.Chmod(f.privateBinary, 0755); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			f := newArtifactFixture(t)
			before := f.digest(t)
			change(t, f)
			if after := f.digest(t); before == after {
				t.Fatal("changed runtime input retained its digest")
			}
		})
	}
}

func TestRuntimeArtifactProofDoesNotBindTimestamps(t *testing.T) {
	f := newArtifactFixture(t)
	before := f.digest(t)
	stamp := time.Unix(100, 0)
	if err := os.Chtimes(f.privateBinary, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	if after := f.digest(t); after != before {
		t.Fatal("timestamp-only change altered stable digest")
	}
}

func TestRuntimeArtifactCaptureRefusals(t *testing.T) {
	changes := map[string]func(*testing.T, *artifactFixture){
		"missing private command": func(t *testing.T, f *artifactFixture) {
			if err := os.Remove(f.opts.VIPSHeaderCommand); err != nil {
				t.Fatal(err)
			}
		},
		"relative command": func(_ *testing.T, f *artifactFixture) { f.opts.VIPSCommand = "bin/carlina-vips" },
		"unclean command": func(_ *testing.T, f *artifactFixture) {
			f.opts.VIPSCommand = filepath.Dir(f.opts.VIPSCommand) + "/../bin/carlina-vips"
		},
		"mixed command prefix": func(_ *testing.T, f *artifactFixture) { f.opts.VIPSHeaderCommand = f.opts.VIPSCommand },
		"private symlink escape": func(t *testing.T, f *artifactFixture) {
			if err := os.Symlink(f.dependency, filepath.Join(f.prefix, "escape")); err != nil {
				t.Fatal(err)
			}
		},
		"private directory symlink": func(t *testing.T, f *artifactFixture) {
			if err := os.Symlink(filepath.Dir(f.dependency), filepath.Join(f.prefix, "escape")); err != nil {
				t.Fatal(err)
			}
		},
		"private FIFO": func(t *testing.T, f *artifactFixture) {
			if err := unix.Mkfifo(filepath.Join(f.prefix, "fifo"), 0600); err != nil {
				t.Fatal(err)
			}
		},
		"plugin subdirectory": func(t *testing.T, f *artifactFixture) {
			if err := os.Mkdir(filepath.Join(filepath.Dir(f.plugin), "unexpected"), 0755); err != nil {
				t.Fatal(err)
			}
		},
		"plugin FIFO": func(t *testing.T, f *artifactFixture) {
			if err := unix.Mkfifo(filepath.Join(filepath.Dir(f.plugin), "fifo.so"), 0600); err != nil {
				t.Fatal(err)
			}
		},
		"plugin invalid ELF": func(t *testing.T, f *artifactFixture) { artifactWrite(t, f.plugin, []byte("not an ELF")) },
		"missing dependency": func(t *testing.T, f *artifactFixture) {
			if err := os.Remove(f.dependency); err != nil {
				t.Fatal(err)
			}
		},
		"dependency outside policy": func(t *testing.T, f *artifactFixture) {
			path := filepath.Join(f.root, "unrelated.so")
			artifactWrite(t, path, artifactFixtureELF(8))
			f.resolution[0] = path
		},
		"nonempty preload": func(t *testing.T, f *artifactFixture) {
			artifactWrite(t, filepath.Join(f.config.systemRoot, artifactPreload), []byte("unapproved.so\n"))
		},
		"invalid ICC": func(t *testing.T, f *artifactFixture) { artifactWrite(t, f.opts.ICCProfile, []byte("invalid")) },
		"ICC FIFO": func(t *testing.T, f *artifactFixture) {
			if err := os.Remove(f.opts.ICCProfile); err != nil {
				t.Fatal(err)
			}
			if err := unix.Mkfifo(f.opts.ICCProfile, 0600); err != nil {
				t.Fatal(err)
			}
		},
		"ICC size limit": func(t *testing.T, f *artifactFixture) {
			if err := os.Truncate(f.opts.ICCProfile, iccprofile.MaxProfileBytes+1); err != nil {
				t.Fatal(err)
			}
		},
		"private size limit": func(t *testing.T, f *artifactFixture) {
			if err := os.Truncate(f.privateLibrary, artifactMaxFileBytes+1); err != nil {
				t.Fatal(err)
			}
		},
		"file count":       func(_ *testing.T, f *artifactFixture) { f.config.maxFiles = 2 },
		"per-file limit":   func(_ *testing.T, f *artifactFixture) { f.config.maxFileBytes = 64 },
		"total byte limit": func(_ *testing.T, f *artifactFixture) { f.config.maxBytes = 128 },
		"directory depth":  func(_ *testing.T, f *artifactFixture) { f.config.maxDepth = 1 },
		"mutation while hashing": func(t *testing.T, f *artifactFixture) {
			f.config.afterRead = func(path string) {
				if path == f.privateBinary {
					artifactWrite(t, path, artifactFixtureELF(9))
				}
			}
		},
		"replacement while hashing": func(t *testing.T, f *artifactFixture) {
			f.config.afterRead = func(path string) {
				if path != f.privateBinary {
					return
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				artifactWrite(t, path, artifactFixtureELF(1))
			}
		},
		"loader nonzero": func(_ *testing.T, f *artifactFixture) {
			f.config.run = func(context.Context, string, []string, []string) ([]byte, error) {
				return []byte("private diagnostics"), errors.New("exit status")
			}
		},
		"loader invalid output": func(_ *testing.T, f *artifactFixture) {
			f.config.run = func(context.Context, string, []string, []string) ([]byte, error) {
				return []byte("lib.so => not found\n"), nil
			}
		},
		"loader timeout": func(_ *testing.T, f *artifactFixture) {
			f.config.loaderTimeout = time.Millisecond
			f.config.run = func(ctx context.Context, _ string, _, _ []string) ([]byte, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			}
		},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			f := newArtifactFixture(t)
			change(t, f)
			digest, err := captureRuntimeArtifacts(context.Background(), f.opts, f.config)
			if err == nil || digest != "" {
				t.Fatal("unsafe capture returned a digest")
			}
		})
	}
}

func TestRuntimeArtifactICCCandidateSelection(t *testing.T) {
	f := newArtifactFixture(t)
	profile, err := os.ReadFile(f.opts.ICCProfile)
	if err != nil {
		t.Fatal(err)
	}
	f.opts.ICCProfile = ""
	candidates := iccprofile.SystemCandidates()
	second := filepath.Join(f.config.systemRoot, candidates[1])
	artifactWrite(t, second, profile)
	fallback := f.digest(t)
	first := filepath.Join(f.config.systemRoot, candidates[0])
	artifactWrite(t, first, []byte("invalid first existing profile"))
	if digest, err := captureRuntimeArtifacts(context.Background(), f.opts, f.config); err == nil || digest != "" {
		t.Fatal("invalid first profile fell through to another candidate")
	}
	artifactWrite(t, first, profile)
	if selected := f.digest(t); selected == fallback {
		t.Fatal("changed selected ICC path retained digest")
	}
}

func TestOpenRuntimeArtifactFile(t *testing.T) {
	root := t.TempDir()
	regular := filepath.Join(root, "regular")
	artifactWrite(t, regular, []byte("bounded fixture"))
	file, err := openRuntimeArtifactFile(regular)
	if err != nil {
		t.Fatal("regular fixture refused")
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(regular, link); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(root, "fifo")
	if err := unix.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{link, fifo, root} {
		file, err := openRuntimeArtifactFile(path)
		if err == nil {
			_ = file.Close()
			t.Fatal("nonregular or symlink fixture accepted")
		}
	}
	_, err = openRuntimeArtifactFile(filepath.Join(root, "missing"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatal("pathless missing-file status was lost")
	}
	var pathError *os.PathError
	if errors.As(err, &pathError) {
		t.Fatal("missing-file error retained a path")
	}
}

func TestRuntimeArtifactCancellation(t *testing.T) {
	f := newArtifactFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if digest, err := captureRuntimeArtifacts(ctx, f.opts, f.config); err == nil || digest != "" {
		t.Fatal("cancelled capture returned a digest")
	}
	f.config.afterRead = func(string) { cancel() }
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	if digest, err := captureRuntimeArtifacts(ctx, f.opts, f.config); err == nil || digest != "" {
		t.Fatal("capture ignored cancellation during hashing")
	}
}

func TestRuntimeArtifactClosedEnvironment(t *testing.T) {
	for _, name := range []string{"LD_PRELOAD", "LD_AUDIT", "LD_LIBRARY_PATH", "LD_DEBUG", "BASH_ENV", "ENV", "PATH"} {
		t.Setenv(name, "/untrusted")
	}
	f := newArtifactFixture(t)
	_ = f.digest(t)
	if f.calls == 0 {
		t.Fatal("fixture never exercised resolver")
	}
	env := nativeRuntimeEnvironment()
	env[0] = "changed"
	if !reflect.DeepEqual(nativeRuntimeEnvironment(), []string{"LC_ALL=C", "LANG=C", "PATH=/usr/bin:/bin"}) {
		t.Fatal("environment returned shared storage")
	}
}

func TestRuntimeArtifactSystemAliasesAndEmptyPreload(t *testing.T) {
	f := newArtifactFixture(t)
	alias := filepath.Join(filepath.Dir(f.dependency), "libalias.so")
	if err := os.Symlink(f.dependency, alias); err != nil {
		t.Fatal(err)
	}
	f.resolution[0] = alias
	artifactWrite(t, filepath.Join(f.config.systemRoot, artifactPreload), nil)
	_ = f.digest(t)
}

func TestRuntimeArtifactRechecksAfterResolver(t *testing.T) {
	for _, scenario := range []string{"dependency", "plugin inventory", "preload appears", "ICC"} {
		t.Run(scenario, func(t *testing.T) {
			f := newArtifactFixture(t)
			runner := f.config.run
			f.config.run = func(ctx context.Context, loader string, args, env []string) ([]byte, error) {
				output, err := runner(ctx, loader, args, env)
				if f.calls == 2 {
					switch scenario {
					case "dependency":
						artifactWrite(t, f.dependency, artifactFixtureELF(99))
					case "plugin inventory":
						artifactWrite(t, filepath.Join(filepath.Dir(f.plugin), "late.so"), artifactFixtureELF(99))
					case "preload appears":
						artifactWrite(t, filepath.Join(f.config.systemRoot, artifactPreload), []byte("late.so"))
					case "ICC":
						artifactWrite(t, f.opts.ICCProfile, []byte("changed"))
					}
				}
				return output, err
			}
			if digest, err := captureRuntimeArtifacts(context.Background(), f.opts, f.config); err == nil || digest != "" {
				t.Fatal("post-resolution mutation returned a digest")
			}
		})
	}
}

func TestParseRuntimeArtifactLoaderOutput(t *testing.T) {
	valid := "\tlinux-vdso.so.1 (0x123)\n\tlibc.so.6 => /usr/lib/libc.so.6 (0x456)\n\t/lib64/ld-linux-x86-64.so.2 (0x789)\n"
	first, err := parseArtifactLoaderOutput([]byte(valid))
	if err != nil || len(first) != 3 || first[1].path != "/usr/lib/libc.so.6" {
		t.Fatal("valid glibc list refused")
	}
	second, err := parseArtifactLoaderOutput([]byte(strings.ReplaceAll(valid, "0x123", "0xabcd")))
	if err != nil || !reflect.DeepEqual(first, second) {
		t.Fatal("ASLR affected normalized resolution")
	}
	for _, invalid := range []string{
		"", "\n", valid + "\n", "libc.so.6 => not found\n", "libc.so.6 => relative (0x1)\n",
		"libc.so.6 => /usr/lib/libc.so.6\n", "unexpected diagnostic\n", "statically linked\n",
		"linux-unknown.so.1 (0x1)\n", "libc.so.6 => /usr/lib/../lib/libc.so.6 (0x1)\n",
		"libc.so.6 => /usr/lib/libc.so.6 (0x1)\x00\n", valid + "libc.so.6 => /usr/lib/other.so (0x1)\n",
		strings.Repeat("a", artifactMaxOutput+1),
	} {
		if _, err := parseArtifactLoaderOutput([]byte(invalid)); err == nil {
			t.Fatalf("invalid loader output accepted: %.80q", invalid)
		}
	}
}

func TestRuntimeArtifactOutputBound(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	output := &artifactBoundedOutput{cancel: cancel}
	if _, err := output.Write(bytes.Repeat([]byte{'x'}, artifactMaxOutput)); err != nil {
		t.Fatal(err)
	}
	if _, err := output.Write([]byte{'x'}); err == nil || !output.overflow || ctx.Err() == nil {
		t.Fatal("overflow did not cancel bounded resolver")
	}
	if output.buffer.Len() != artifactMaxOutput {
		t.Fatal("resolver retained excess output")
	}
}

func TestRuntimeArtifactPublicErrorsAreGeneric(t *testing.T) {
	digest, err := RuntimeArtifactDigest(context.Background(), RuntimeArtifactOptions{VIPSCommand: "/private/fixture/path"})
	if digest != "" || err == nil || err.Error() != "native runtime artifacts unavailable" {
		t.Fatal("public error exposed capture details")
	}
}

const (
	artifactFixtureLoadHeader     = 64
	artifactFixtureDynamicHeader  = 120
	artifactFixtureExtraHeader    = 176
	artifactFixtureProgramPayload = 256
	artifactFixtureVirtualBase    = 0x400000
)

// Two program headers describe the load mapping and payload. There are no
// section headers, so section-based dynamic-tag lookup cannot enforce policy.
func artifactFixtureProgramELF(programType elf.ProgType, payload []byte) []byte {
	data := make([]byte, artifactFixtureProgramPayload+len(payload))
	copy(data, artifactFixtureELF(0)[:64])
	binary.LittleEndian.PutUint64(data[32:], 64) // e_phoff
	binary.LittleEndian.PutUint16(data[56:], 2)  // e_phnum
	load := data[artifactFixtureLoadHeader:artifactFixtureDynamicHeader]
	binary.LittleEndian.PutUint32(load, uint32(elf.PT_LOAD))
	binary.LittleEndian.PutUint32(load[4:], uint32(elf.PF_R))
	binary.LittleEndian.PutUint64(load[16:], artifactFixtureVirtualBase)
	binary.LittleEndian.PutUint64(load[32:], uint64(len(data)))
	binary.LittleEndian.PutUint64(load[40:], uint64(len(data)))
	binary.LittleEndian.PutUint64(load[48:], uint64(os.Getpagesize()))
	program := data[artifactFixtureDynamicHeader:artifactFixtureExtraHeader]
	binary.LittleEndian.PutUint32(program, uint32(programType))
	binary.LittleEndian.PutUint32(program[4:], uint32(elf.PF_R))
	binary.LittleEndian.PutUint64(program[8:], artifactFixtureProgramPayload)
	binary.LittleEndian.PutUint64(program[16:], artifactFixtureVirtualBase+artifactFixtureProgramPayload)
	binary.LittleEndian.PutUint64(program[32:], uint64(len(payload)))
	binary.LittleEndian.PutUint64(program[40:], uint64(len(payload)))
	binary.LittleEndian.PutUint64(program[48:], 8)
	copy(data[artifactFixtureProgramPayload:], payload)
	return data
}

func artifactFixtureDynamic(tags ...elf.DynTag) []byte {
	data := make([]byte, 16*len(tags))
	for index, tag := range tags {
		binary.LittleEndian.PutUint64(data[index*16:], uint64(tag))
	}
	return artifactFixtureProgramELF(elf.PT_DYNAMIC, data)
}

func TestRuntimeArtifactRejectsLoaderDirectivesBeforeResolving(t *testing.T) {
	for _, tag := range []elf.DynTag{elf.DT_AUDIT, elf.DT_DEPAUDIT, elf.DT_FILTER, elf.DT_AUXILIARY, elf.DT_CONFIG} {
		t.Run(tag.String(), func(t *testing.T) {
			f := newArtifactFixture(t)
			artifactWrite(t, f.privateLibrary, artifactFixtureDynamic(tag, elf.DT_NULL))
			if digest, err := captureRuntimeArtifacts(context.Background(), f.opts, f.config); err == nil || digest != "" {
				t.Fatal("unsupported loader directive returned a digest")
			}
			if f.calls != 0 {
				t.Fatal("resolver ran before private ELF static refusal")
			}
		})
	}
}

func TestRuntimeArtifactRejectsMalformedELFBeforeResolving(t *testing.T) {
	fixtures := map[string]func() []byte{
		"dynamic table exceeds 1 MiB": func() []byte {
			return artifactFixtureProgramELF(elf.PT_DYNAMIC, make([]byte, (1<<20)+16))
		},
		"dynamic table not entry aligned": func() []byte {
			return artifactFixtureProgramELF(elf.PT_DYNAMIC, make([]byte, 17))
		},
		"dynamic table empty": func() []byte {
			return artifactFixtureProgramELF(elf.PT_DYNAMIC, nil)
		},
		"dynamic table without terminator": func() []byte {
			return artifactFixtureDynamic(elf.DT_NEEDED)
		},
		"dynamic table out of file": func() []byte {
			data := artifactFixtureDynamic(elf.DT_NULL)
			binary.LittleEndian.PutUint64(data[artifactFixtureDynamicHeader+32:], 32)
			return data
		},
		"dynamic offset overflow": func() []byte {
			data := artifactFixtureDynamic(elf.DT_NULL)
			binary.LittleEndian.PutUint64(data[artifactFixtureDynamicHeader+8:], ^uint64(0))
			return data
		},
		"alternate interpreter": func() []byte {
			return artifactFixtureProgramELF(elf.PT_INTERP, []byte("/lib64/ld-other-x86-64.so.2\x00"))
		},
		"interpreter without NUL": func() []byte {
			return artifactFixtureProgramELF(elf.PT_INTERP, []byte("/lib64/ld-linux-x86-64.so.2"))
		},
		"interpreter with trailing data": func() []byte {
			return artifactFixtureProgramELF(elf.PT_INTERP, []byte("/lib64/ld-linux-x86-64.so.2\x00x"))
		},
		"ELF32": func() []byte {
			data := artifactFixtureELF(1)
			data[4] = byte(elf.ELFCLASS32)
			return data
		},
		"big endian": func() []byte {
			data := artifactFixtureELF(1)
			data[5] = byte(elf.ELFDATA2MSB)
			return data
		},
		"unsupported machine": func() []byte {
			data := artifactFixtureELF(1)
			binary.LittleEndian.PutUint16(data[18:], uint16(elf.EM_AARCH64))
			return data
		},
	}
	for name, fixture := range fixtures {
		t.Run(name, func(t *testing.T) {
			f := newArtifactFixture(t)
			artifactWrite(t, f.privateBinary, fixture())
			if digest, err := captureRuntimeArtifacts(context.Background(), f.opts, f.config); err == nil || digest != "" {
				t.Fatal("malformed or unsupported ELF returned a digest")
			}
			if f.calls != 0 {
				t.Fatal("resolver ran before private ELF static refusal")
			}
		})
	}
}

func TestRuntimeArtifactSupportedELFProgramHeaders(t *testing.T) {
	fixtures := map[string][]byte{
		"static DSO without dynamic table": artifactFixtureELF(1),
		"terminated dynamic table":         artifactFixtureDynamic(elf.DT_NEEDED, elf.DT_NULL),
		"exact interpreter":                artifactFixtureProgramELF(elf.PT_INTERP, []byte("/lib64/ld-linux-x86-64.so.2\x00")),
	}
	for name, fixture := range fixtures {
		t.Run(name, func(t *testing.T) {
			f := newArtifactFixture(t)
			artifactWrite(t, f.privateBinary, fixture)
			_ = f.digest(t)
			if f.calls == 0 {
				t.Fatal("supported ELF did not reach resolver seam")
			}
		})
	}
}

func TestRuntimeArtifactRejectsUnsealedLaunchersBeforeResolving(t *testing.T) {
	for _, name := range []string{"carlina-vips", "carlina-vipsheader", "carlina-libraw-capabilities"} {
		t.Run(name, func(t *testing.T) {
			f := newArtifactFixture(t)
			path := filepath.Join(f.prefix, runtimecontract.MediaStackIdentity, "bin", name)
			artifactWrite(t, path, []byte("#!/bin/sh\nunsupported launcher\n"))
			if digest, err := captureRuntimeArtifacts(context.Background(), f.opts, f.config); err == nil || digest != "" {
				t.Fatal("unsealed launcher returned a digest")
			}
			if f.calls != 0 {
				t.Fatal("resolver ran before launcher refusal")
			}
		})
	}
}

func TestRuntimeArtifactRejectsDynamicOffsetDecoyBeforeResolving(t *testing.T) {
	f := newArtifactFixture(t)
	data := artifactFixtureDynamic(elf.DT_AUDIT, elf.DT_NULL)
	decoyOffset := len(data)
	data = append(data, make([]byte, 32)...)
	// The mapped audit table remains at its original virtual address. Only the
	// dynamic header's file offset is redirected to an inert DT_NULL table.
	binary.LittleEndian.PutUint64(data[artifactFixtureDynamicHeader+8:], uint64(decoyOffset))
	artifactWrite(t, f.privateLibrary, data)
	if digest, err := captureRuntimeArtifacts(context.Background(), f.opts, f.config); err == nil || digest != "" {
		t.Fatal("unmapped DT_NULL decoy bypassed dynamic validation")
	}
	if f.calls != 0 {
		t.Fatal("resolver ran before dynamic mapping refusal")
	}
}

func TestRuntimeArtifactRejectsInvalidLoadMappingsBeforeResolving(t *testing.T) {
	fixtures := map[string]func([]byte) []byte{
		"dynamic without LOAD": func(data []byte) []byte {
			binary.LittleEndian.PutUint32(data[artifactFixtureLoadHeader:], uint32(elf.PT_NULL))
			return data
		},
		"uncovered dynamic address": func(data []byte) []byte {
			binary.LittleEndian.PutUint64(data[artifactFixtureDynamicHeader+16:], artifactFixtureVirtualBase+uint64(2*os.Getpagesize()))
			return data
		},
		"dynamic in BSS": func(data []byte) []byte {
			binary.LittleEndian.PutUint64(data[artifactFixtureLoadHeader+40:], uint64(len(data)+64))
			binary.LittleEndian.PutUint64(data[artifactFixtureDynamicHeader+16:], artifactFixtureVirtualBase+uint64(len(data)+16))
			return data
		},
		"dynamic extends into BSS": func(data []byte) []byte {
			binary.LittleEndian.PutUint64(data[artifactFixtureLoadHeader+40:], uint64(len(data)+64))
			binary.LittleEndian.PutUint64(data[artifactFixtureDynamicHeader+16:], artifactFixtureVirtualBase+uint64(len(data)-8))
			return data
		},
		"LOAD file size exceeds memory size": func(data []byte) []byte {
			binary.LittleEndian.PutUint64(data[artifactFixtureLoadHeader+40:], uint64(len(data)-1))
			return data
		},
		"LOAD file range out of bounds": func(data []byte) []byte {
			binary.LittleEndian.PutUint64(data[artifactFixtureLoadHeader+32:], uint64(len(data)+1))
			binary.LittleEndian.PutUint64(data[artifactFixtureLoadHeader+40:], uint64(len(data)+1))
			return data
		},
		"LOAD offset overflow": func(data []byte) []byte {
			binary.LittleEndian.PutUint64(data[artifactFixtureLoadHeader+8:], ^uint64(0))
			return data
		},
		"LOAD virtual range overflow": func(data []byte) []byte {
			page := uint64(os.Getpagesize())
			binary.LittleEndian.PutUint64(data[artifactFixtureLoadHeader+16:], ^uint64(0)-page+1)
			binary.LittleEndian.PutUint64(data[artifactFixtureLoadHeader+40:], page*2)
			return data
		},
		"LOAD rounded virtual range overflow": func(data []byte) []byte {
			page := uint64(os.Getpagesize())
			binary.LittleEndian.PutUint64(data[artifactFixtureLoadHeader+16:], ^uint64(0)-page+1)
			binary.LittleEndian.PutUint64(data[artifactFixtureLoadHeader+40:], page-1)
			return data
		},
		"LOAD page incongruence": func(data []byte) []byte {
			binary.LittleEndian.PutUint64(data[artifactFixtureLoadHeader+16:], artifactFixtureVirtualBase+1)
			return data
		},
		"dynamic virtual range overflow": func(data []byte) []byte {
			binary.LittleEndian.PutUint64(data[artifactFixtureDynamicHeader+16:], ^uint64(0)-7)
			return data
		},
		"ambiguous overlapping LOADs": func(data []byte) []byte {
			binary.LittleEndian.PutUint16(data[56:], 3)
			copy(data[artifactFixtureExtraHeader:], data[artifactFixtureLoadHeader:artifactFixtureDynamicHeader])
			return data
		},
		"rounded page overlap": func(data []byte) []byte {
			binary.LittleEndian.PutUint16(data[56:], 3)
			load := data[artifactFixtureExtraHeader : artifactFixtureExtraHeader+56]
			binary.LittleEndian.PutUint32(load, uint32(elf.PT_LOAD))
			binary.LittleEndian.PutUint64(load[8:], uint64(len(data)))
			binary.LittleEndian.PutUint64(load[16:], artifactFixtureVirtualBase+uint64(len(data)))
			binary.LittleEndian.PutUint64(load[40:], 1)
			return data
		},
		"overlap with BSS extent": func(data []byte) []byte {
			page := uint64(os.Getpagesize())
			binary.LittleEndian.PutUint16(data[56:], 3)
			binary.LittleEndian.PutUint64(data[artifactFixtureLoadHeader+40:], page*2)
			load := data[artifactFixtureExtraHeader : artifactFixtureExtraHeader+56]
			binary.LittleEndian.PutUint32(load, uint32(elf.PT_LOAD))
			binary.LittleEndian.PutUint64(load[16:], artifactFixtureVirtualBase+page)
			binary.LittleEndian.PutUint64(load[32:], 1)
			binary.LittleEndian.PutUint64(load[40:], 1)
			return data
		},
	}
	for name, change := range fixtures {
		t.Run(name, func(t *testing.T) {
			f := newArtifactFixture(t)
			artifactWrite(t, f.privateBinary, change(artifactFixtureDynamic(elf.DT_NULL)))
			if digest, err := captureRuntimeArtifacts(context.Background(), f.opts, f.config); err == nil || digest != "" {
				t.Fatal("invalid LOAD/dynamic mapping returned a digest")
			}
			if f.calls != 0 {
				t.Fatal("resolver ran before LOAD/dynamic mapping refusal")
			}
		})
	}
}
