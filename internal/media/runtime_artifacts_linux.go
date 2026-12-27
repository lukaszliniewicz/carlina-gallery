//go:build linux && amd64

package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"encoding/hex"
	"hash"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/iccprofile"
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimecontract"
	"golang.org/x/sys/unix"
)

const (
	artifactLoader                         = "/lib64/ld-linux-x86-64.so.2"
	artifactPreload                        = "/etc/ld.so.preload"
	artifactMaxFiles                       = 4096
	artifactMaxBytes                 int64 = 1 << 30
	artifactMaxFileBytes             int64 = 128 << 20
	artifactMaxDepth                       = 32
	artifactMaxOutput                      = 256 << 10
	artifactCaptureTimeout                 = 10 * time.Second
	artifactLoaderTimeout                  = 2 * time.Second
	artifactMaxDynamicBytes                = 1 << 20
	artifactVIPSLauncherSHA256             = "34efa84cb47dd89d894cd9f6096bb7e4bdf022a5b6458ed05960f3d54b69d65d"
	artifactVIPSHeaderLauncherSHA256       = "b7042151adcca185c3cc48467581cc31ebae7766c96a37101bddf2b134f1f224"
)

var artifactPluginDirs = []string{
	"/usr/lib/x86_64-linux-gnu/libheif/plugins",
	"/usr/lib64/libheif/plugins",
	"/usr/lib/libheif/plugins",
}

type artifactLoaderRunner func(context.Context, string, []string, []string) ([]byte, error)

// These seams are internal and instance-local: tests cannot change production
// path policy or install a process-global runner.
type artifactCaptureConfig struct {
	systemRoot    string
	run           artifactLoaderRunner
	maxFiles      int
	maxBytes      int64
	maxFileBytes  int64
	maxDepth      int
	loaderTimeout time.Duration
	afterRead     func(string)
}

func defaultArtifactCaptureConfig() artifactCaptureConfig {
	return artifactCaptureConfig{
		run: runArtifactLoader, maxFiles: artifactMaxFiles,
		maxBytes: artifactMaxBytes, maxFileBytes: artifactMaxFileBytes,
		maxDepth: artifactMaxDepth, loaderTimeout: artifactLoaderTimeout,
	}
}

func runtimeArtifactDigest(ctx context.Context, opts RuntimeArtifactOptions) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, artifactCaptureTimeout)
	defer cancel()
	return captureRuntimeArtifacts(ctx, opts, defaultArtifactCaptureConfig())
}

type artifactVersion struct {
	dev   uint64
	ino   uint64
	size  int64
	mode  uint32
	mtime unix.Timespec
	ctime unix.Timespec
}

func artifactPathVersion(path string) (artifactVersion, error) {
	var stat unix.Stat_t
	if err := unix.Lstat(path, &stat); err != nil {
		return artifactVersion{}, errRuntimeArtifacts
	}
	return artifactVersion{uint64(stat.Dev), stat.Ino, stat.Size, stat.Mode, stat.Mtim, stat.Ctim}, nil
}

func artifactDescriptorVersion(file *os.File) (artifactVersion, error) {
	var stat unix.Stat_t
	if err := unix.Fstat(int(file.Fd()), &stat); err != nil {
		return artifactVersion{}, errRuntimeArtifacts
	}
	return artifactVersion{uint64(stat.Dev), stat.Ino, stat.Size, stat.Mode, stat.Mtim, stat.Ctim}, nil
}

type artifactLookup struct {
	path      string
	canonical string
	version   artifactVersion
	absent    bool
}

type artifactFile struct {
	version artifactVersion
	sha     string
	elf     bool
}

type artifactCapture struct {
	ctx         context.Context
	config      artifactCaptureConfig
	proof       hash.Hash
	prefix      string
	vipsRoot    string
	files       map[string]artifactFile
	lookups     []artifactLookup
	directories map[string]artifactVersion
	bytes       int64
	loader      string
	libraryPath string
}

// Each field is length-framed; neither filenames nor loader labels can inject
// another proof record. Volatile filesystem versions are checked, never hashed.
func (c *artifactCapture) record(fields ...string) {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(fields)))
	_, _ = c.proof.Write(length[:])
	for _, field := range fields {
		binary.BigEndian.PutUint64(length[:], uint64(len(field)))
		_, _ = c.proof.Write(length[:])
		_, _ = io.WriteString(c.proof, field)
	}
}

func captureRuntimeArtifacts(ctx context.Context, opts RuntimeArtifactOptions, config artifactCaptureConfig) (string, error) {
	c := &artifactCapture{ctx: ctx, config: config, proof: sha256.New(),
		files: make(map[string]artifactFile), directories: make(map[string]artifactVersion)}
	if err := c.configure(opts); err != nil {
		return "", errRuntimeArtifacts
	}
	c.record("carlina-native-artifact-proof", "v1", runtimecontract.MediaStackIdentity)
	c.record(append([]string{"environment"}, nativeRuntimeEnvironment()...)...)
	c.record("loader-environment", "LD_LIBRARY_PATH="+c.libraryPath)
	if err := c.preload(); err != nil {
		return "", errRuntimeArtifacts
	}
	privateELFs, err := c.inventoryPrivate()
	if err != nil {
		return "", errRuntimeArtifacts
	}
	if err := c.captureProfile(opts.ICCProfile); err != nil {
		return "", errRuntimeArtifacts
	}
	plugins, err := c.inventoryPlugins()
	if err != nil {
		return "", errRuntimeArtifacts
	}
	loader, err := c.captureFile("loader", c.systemPath(artifactLoader), config.maxFileBytes, true)
	if err != nil || !loader.elf {
		return "", errRuntimeArtifacts
	}
	c.loader = c.systemPath(artifactLoader)
	targets := append(privateELFs, plugins...)
	for _, path := range []string{"/usr/bin/env", "/usr/bin/bash", "/usr/bin/dirname"} {
		path = c.systemPath(path)
		file, err := c.captureFile("shell-helper", path, config.maxFileBytes, true)
		if err != nil || !file.elf {
			return "", errRuntimeArtifacts
		}
		targets = append(targets, path)
	}
	for _, target := range targets {
		if err := c.resolve(target); err != nil {
			return "", errRuntimeArtifacts
		}
	}
	if err := c.recheck(); err != nil {
		return "", errRuntimeArtifacts
	}
	return hex.EncodeToString(c.proof.Sum(nil)), nil
}

func (c *artifactCapture) captureProfile(configured string) error {
	configured = strings.TrimSpace(configured)
	candidates := iccprofile.SystemCandidates()
	if configured != "" {
		path, err := filepath.Abs(configured)
		if err != nil {
			return errRuntimeArtifacts
		}
		candidates = []string{path}
	}
	for _, candidate := range candidates {
		path := candidate
		if configured == "" {
			path = c.systemPath(candidate)
		}
		if _, err := os.Lstat(path); os.IsNotExist(err) && configured == "" {
			c.lookups = append(c.lookups, artifactLookup{path: path, absent: true})
			c.record("icc-candidate", candidate, "absent")
			continue
		} else if err != nil {
			return errRuntimeArtifacts
		}
		_, err := c.captureFile("icc-profile", path, iccprofile.MaxProfileBytes, false)
		return err
	}
	return errRuntimeArtifacts
}

func (c *artifactCapture) systemPath(path string) string {
	if c.config.systemRoot == "" {
		return path
	}
	return filepath.Join(c.config.systemRoot, path)
}

func cleanArtifactPath(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && !strings.ContainsAny(path, "\x00\n\r")
}

func (c *artifactCapture) configure(opts RuntimeArtifactOptions) error {
	for _, path := range []string{opts.VIPSCommand, opts.VIPSHeaderCommand, opts.LibRawCapabilitiesCommand} {
		if !cleanArtifactPath(path) {
			return errRuntimeArtifacts
		}
	}
	bin := filepath.Dir(opts.VIPSCommand)
	stack := filepath.Dir(bin)
	root := filepath.Dir(stack)
	if filepath.Base(root) != "prefix" || filepath.Base(bin) != "bin" || filepath.Base(stack) != runtimecontract.MediaStackIdentity ||
		opts.VIPSCommand != filepath.Join(bin, "carlina-vips") ||
		opts.VIPSHeaderCommand != filepath.Join(bin, "carlina-vipsheader") ||
		opts.LibRawCapabilitiesCommand != filepath.Join(bin, "carlina-libraw-capabilities") {
		return errRuntimeArtifacts
	}
	version, err := artifactPathVersion(root)
	if err != nil || version.mode&unix.S_IFMT != unix.S_IFDIR {
		return errRuntimeArtifacts
	}
	canonical, err := filepath.EvalSymlinks(root)
	if err != nil {
		return errRuntimeArtifacts
	}
	c.prefix = canonical
	c.vipsRoot = filepath.Join(canonical, runtimecontract.MediaStackIdentity)
	c.lookups = append(c.lookups, artifactLookup{path: root, canonical: canonical, version: version})
	c.libraryPath = strings.Join([]string{
		filepath.Join(c.vipsRoot, "lib/x86_64-linux-gnu"),
		filepath.Join(c.prefix, "libraw-0.22.2/lib/x86_64-linux-gnu"),
		filepath.Join(c.prefix, "libjxl-0.12.0/usr/lib/x86_64-linux-gnu"),
	}, ":")
	for _, path := range []string{opts.VIPSCommand, opts.VIPSHeaderCommand, opts.LibRawCapabilitiesCommand} {
		rel, err := filepath.Rel(root, path)
		if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
			return errRuntimeArtifacts
		}
		// Inventory verifies every intermediate private entry without following
		// links. Remember the selected lookup as well as its canonical location.
		c.record("command", path, filepath.Join(c.prefix, rel))
	}
	return c.ctx.Err()
}

func (c *artifactCapture) rememberDirectory(path string) error {
	if err := c.ctx.Err(); err != nil {
		return err
	}
	version, err := artifactPathVersion(path)
	if err != nil || version.mode&unix.S_IFMT != unix.S_IFDIR {
		return errRuntimeArtifacts
	}
	c.directories[path] = version
	return nil
}

func (c *artifactCapture) directoryEntries(path string, visit func(os.DirEntry) error) error {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_DIRECTORY, 0)
	if err != nil {
		return errRuntimeArtifacts
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	before, err := artifactDescriptorVersion(file)
	if err != nil || before != c.directories[path] {
		return errRuntimeArtifacts
	}
	for {
		if c.ctx.Err() != nil {
			return errRuntimeArtifacts
		}
		entries, err := file.ReadDir(128)
		for _, entry := range entries {
			if c.ctx.Err() != nil {
				return errRuntimeArtifacts
			}
			if err := visit(entry); err != nil {
				return err
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return errRuntimeArtifacts
		}
	}
	after, err := artifactDescriptorVersion(file)
	if err != nil || after != before {
		return errRuntimeArtifacts
	}
	return nil
}

func (c *artifactCapture) inventoryPrivate() ([]string, error) {
	var paths []string
	var walk func(string, int) error
	walk = func(directory string, depth int) error {
		if depth > c.config.maxDepth {
			return errRuntimeArtifacts
		}
		if err := c.rememberDirectory(directory); err != nil {
			return err
		}
		return c.directoryEntries(directory, func(entry os.DirEntry) error {
			path := filepath.Join(directory, entry.Name())
			version, err := artifactPathVersion(path)
			if err != nil {
				return errRuntimeArtifacts
			}
			switch version.mode & unix.S_IFMT {
			case unix.S_IFDIR:
				if err := walk(path, depth+1); err != nil {
					return err
				}
			case unix.S_IFREG:
				paths = append(paths, path)
				if len(paths) > c.config.maxFiles {
					return errRuntimeArtifacts
				}
			default:
				return errRuntimeArtifacts
			}
			return nil
		})
	}
	if err := walk(c.prefix, 0); err != nil {
		return nil, err
	}
	sort.Strings(paths)
	var targets []string
	for _, path := range paths {
		rel, err := filepath.Rel(c.prefix, path)
		if err != nil {
			return nil, errRuntimeArtifacts
		}
		file, err := c.captureFile("private:"+filepath.ToSlash(rel), path, c.config.maxFileBytes, false)
		if err != nil {
			return nil, err
		}
		if file.elf {
			targets = append(targets, path)
		}
	}
	for _, name := range []string{"carlina-vips", "carlina-vipsheader", "carlina-libraw-capabilities"} {
		if _, ok := c.files[filepath.Join(c.vipsRoot, "bin", name)]; !ok {
			return nil, errRuntimeArtifacts
		}
	}
	return targets, nil
}

func (c *artifactCapture) allowedDependency(path string) bool {
	for _, root := range []string{c.prefix, c.systemPath("/usr/lib"), c.systemPath("/usr/lib64"), c.systemPath("/lib"), c.systemPath("/lib64")} {
		canonical, err := filepath.EvalSymlinks(root)
		if err == nil && artifactWithin(canonical, path) {
			return true
		}
	}
	return false
}

func (c *artifactCapture) allowedDependencyLookup(path string) bool {
	for _, root := range []string{c.prefix, c.systemPath("/usr/lib"), c.systemPath("/usr/lib64"), c.systemPath("/lib"), c.systemPath("/lib64")} {
		if artifactWithin(root, path) {
			return true
		}
	}
	return false
}

func artifactWithin(root, path string) bool {
	return path == root || strings.HasPrefix(path, root+string(filepath.Separator))
}

func (c *artifactCapture) captureFile(label, path string, limit int64, restricted bool) (artifactFile, error) {
	if c.ctx.Err() != nil || !cleanArtifactPath(path) {
		return artifactFile{}, errRuntimeArtifacts
	}
	lookup, err := artifactPathVersion(path)
	if err != nil {
		return artifactFile{}, errRuntimeArtifacts
	}
	canonical, err := filepath.EvalSymlinks(path)
	allowedHelper := label == "shell-helper" && artifactWithin(c.systemPath("/usr/bin"), canonical)
	if err != nil || (restricted && !(c.allowedDependency(canonical) && c.allowedDependencyLookup(path)) && !allowedHelper) {
		return artifactFile{}, errRuntimeArtifacts
	}
	if artifactWithin(c.prefix, path) && (canonical != path || lookup.mode&unix.S_IFMT != unix.S_IFREG) {
		return artifactFile{}, errRuntimeArtifacts
	}
	c.lookups = append(c.lookups, artifactLookup{path: path, canonical: canonical, version: lookup})
	prior, alreadyCaptured := c.files[canonical]
	if file, ok := c.files[canonical]; ok && label != "icc-profile" {
		if file.version.size > limit {
			return artifactFile{}, errRuntimeArtifacts
		}
		c.record("file-reference", label, path, canonical)
		return file, nil
	}
	file, err := openRuntimeArtifactFile(canonical)
	if err != nil {
		return artifactFile{}, errRuntimeArtifacts
	}
	defer file.Close()
	before, err := artifactDescriptorVersion(file)
	if err != nil || before.mode&unix.S_IFMT != unix.S_IFREG || before.size < 0 || before.size > limit ||
		before.size > c.config.maxFileBytes || (!alreadyCaptured && (len(c.files) >= c.config.maxFiles || before.size > c.config.maxBytes-c.bytes)) {
		return artifactFile{}, errRuntimeArtifacts
	}
	pathBefore, err := artifactPathVersion(canonical)
	if err != nil || pathBefore != before {
		return artifactFile{}, errRuntimeArtifacts
	}
	content := sha256.New()
	buffer := make([]byte, 64<<10)
	var size int64
	var magic [4]byte
	var profile []byte
	for {
		if c.ctx.Err() != nil {
			return artifactFile{}, errRuntimeArtifacts
		}
		n, readErr := file.Read(buffer)
		if n > 0 {
			if size < 4 {
				copy(magic[size:], buffer[:min(n, int(4-size))])
			}
			size += int64(n)
			if size > before.size || size > limit {
				return artifactFile{}, errRuntimeArtifacts
			}
			_, _ = content.Write(buffer[:n])
			if label == "icc-profile" {
				profile = append(profile, buffer[:n]...)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return artifactFile{}, errRuntimeArtifacts
		}
	}
	if label == "icc-profile" {
		if _, err := iccprofile.Validate(profile); err != nil {
			return artifactFile{}, errRuntimeArtifacts
		}
	}
	isELF := magic == [4]byte{0x7f, 'E', 'L', 'F'}
	if isELF {
		if err := validateRuntimeArtifactELF(c.ctx, file, before.size); err != nil {
			return artifactFile{}, errRuntimeArtifacts
		}
	}
	digest := hex.EncodeToString(content.Sum(nil))
	switch canonical {
	case filepath.Join(c.vipsRoot, "bin/carlina-vips"):
		if digest != artifactVIPSLauncherSHA256 {
			return artifactFile{}, errRuntimeArtifacts
		}
	case filepath.Join(c.vipsRoot, "bin/carlina-vipsheader"):
		if digest != artifactVIPSHeaderLauncherSHA256 {
			return artifactFile{}, errRuntimeArtifacts
		}
	case filepath.Join(c.vipsRoot, "bin/carlina-libraw-capabilities"):
		if !isELF {
			return artifactFile{}, errRuntimeArtifacts
		}
	}
	if c.config.afterRead != nil {
		c.config.afterRead(path)
	}
	after, err := artifactDescriptorVersion(file)
	if err != nil || before != after || size != before.size {
		return artifactFile{}, errRuntimeArtifacts
	}
	pathAfter, err := artifactPathVersion(canonical)
	if err != nil || before != pathAfter {
		return artifactFile{}, errRuntimeArtifacts
	}
	result := artifactFile{version: before, sha: digest, elf: isELF}
	if alreadyCaptured && (prior.version != result.version || prior.sha != result.sha) {
		return artifactFile{}, errRuntimeArtifacts
	}
	c.files[canonical] = result
	if !alreadyCaptured {
		c.bytes += size
	}
	c.record("file", label, path, canonical, strconv.FormatInt(size, 10),
		strconv.FormatUint(uint64(before.mode&0777), 8), result.sha)
	return result, nil
}

// Loader trace mode can still execute audit callbacks. Reject unsupported
// loader directives statically, using program headers rather than optional ELF
// section tables. Private targets, plugins, loader and helpers are all captured
// before any --list call; discovered system dependencies are checked on capture.
func validateRuntimeArtifactELF(ctx context.Context, file *os.File, size int64) error {
	if ctx.Err() != nil || size < 0 {
		return errRuntimeArtifacts
	}
	parsed, err := elf.NewFile(file)
	if err != nil {
		return errRuntimeArtifacts
	}
	defer parsed.Close()
	if parsed.Class != elf.ELFCLASS64 || parsed.Data != elf.ELFDATA2LSB || parsed.Machine != elf.EM_X86_64 {
		return errRuntimeArtifacts
	}
	loads, err := validateRuntimeArtifactLoads(ctx, parsed.Progs, uint64(size))
	if err != nil {
		return errRuntimeArtifacts
	}
	var dynamicSeen, interpreterSeen bool
	for _, program := range parsed.Progs {
		if ctx.Err() != nil {
			return errRuntimeArtifacts
		}
		if program.Type != elf.PT_DYNAMIC && program.Type != elf.PT_INTERP {
			continue
		}
		if program.Off > uint64(size) || program.Filesz > uint64(size)-program.Off {
			return errRuntimeArtifacts
		}
		switch program.Type {
		case elf.PT_INTERP:
			if interpreterSeen || program.Filesz != uint64(len(artifactLoader)+1) {
				return errRuntimeArtifacts
			}
			interpreterSeen = true
			var interpreter [len(artifactLoader) + 1]byte
			if _, err := file.ReadAt(interpreter[:], int64(program.Off)); err != nil ||
				!bytes.Equal(interpreter[:], []byte(artifactLoader+"\x00")) {
				return errRuntimeArtifacts
			}
		case elf.PT_DYNAMIC:
			if dynamicSeen || program.Filesz == 0 || program.Filesz > artifactMaxDynamicBytes || program.Filesz%16 != 0 {
				return errRuntimeArtifacts
			}
			dynamicSeen = true
			if !runtimeArtifactDynamicFileMapping(program, loads) {
				return errRuntimeArtifacts
			}
			if err := validateRuntimeArtifactDynamic(ctx, file, int64(program.Off), int64(program.Filesz)); err != nil {
				return errRuntimeArtifacts
			}
		}
	}
	return ctx.Err()
}

type artifactLoadMapping struct {
	program *elf.Prog
	start   uint64
	end     uint64
}

func validateRuntimeArtifactLoads(ctx context.Context, programs []*elf.Prog, size uint64) ([]artifactLoadMapping, error) {
	page := uint64(os.Getpagesize())
	if page == 0 {
		return nil, errRuntimeArtifacts
	}
	var loads []artifactLoadMapping
	for _, program := range programs {
		if ctx.Err() != nil {
			return nil, errRuntimeArtifacts
		}
		if program.Type != elf.PT_LOAD {
			continue
		}
		if program.Off > size || program.Filesz > size-program.Off || program.Filesz > program.Memsz ||
			program.Memsz > ^uint64(0)-program.Vaddr || program.Vaddr%page != program.Off%page {
			return nil, errRuntimeArtifacts
		}
		start := program.Vaddr - program.Vaddr%page
		end := program.Vaddr + program.Memsz
		if remainder := end % page; remainder != 0 {
			increment := page - remainder
			if end > ^uint64(0)-increment {
				return nil, errRuntimeArtifacts
			}
			end += increment
		}
		loads = append(loads, artifactLoadMapping{program: program, start: start, end: end})
	}
	sort.Slice(loads, func(i, j int) bool { return loads[i].start < loads[j].start })
	var previousEnd uint64
	for _, load := range loads {
		if ctx.Err() != nil {
			return nil, errRuntimeArtifacts
		}
		if load.start < load.end {
			if load.start < previousEnd {
				return nil, errRuntimeArtifacts
			}
			previousEnd = load.end
		}
	}
	return loads, nil
}

// The loader reads DT_* through PT_DYNAMIC's virtual address. Its file offset
// alone is not authority: it may describe an inert decoy outside that mapping.
func runtimeArtifactDynamicFileMapping(dynamic *elf.Prog, loads []artifactLoadMapping) bool {
	if dynamic.Filesz > ^uint64(0)-dynamic.Vaddr {
		return false
	}
	matches := 0
	for _, load := range loads {
		program := load.program
		if dynamic.Vaddr < program.Vaddr {
			continue
		}
		delta := dynamic.Vaddr - program.Vaddr
		if delta > program.Filesz || dynamic.Filesz > program.Filesz-delta {
			continue
		}
		if program.Off+delta != dynamic.Off {
			return false
		}
		matches++
	}
	return matches == 1
}

func validateRuntimeArtifactDynamic(ctx context.Context, file *os.File, offset, size int64) error {
	var buffer [4096]byte
	for consumed := int64(0); consumed < size; {
		if ctx.Err() != nil {
			return errRuntimeArtifacts
		}
		length := min(int64(len(buffer)), size-consumed)
		if _, err := file.ReadAt(buffer[:length], offset+consumed); err != nil {
			return errRuntimeArtifacts
		}
		for position := int64(0); position < length; position += 16 {
			if ctx.Err() != nil {
				return errRuntimeArtifacts
			}
			tag := elf.DynTag(binary.LittleEndian.Uint64(buffer[position : position+8]))
			switch tag {
			case elf.DT_NULL:
				return nil
			case elf.DT_AUDIT, elf.DT_DEPAUDIT, elf.DT_FILTER, elf.DT_AUXILIARY, elf.DT_CONFIG:
				return errRuntimeArtifacts
			}
		}
		consumed += length
	}
	return errRuntimeArtifacts
}

// openRuntimeArtifactFile never blocks waiting for a FIFO and never follows a
// leaf symlink. Callers that allow system aliases first resolve their canonical
// path and retain lookup/path identity checks around the descriptor read.
func openRuntimeArtifactFile(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		if err == unix.ENOENT {
			return nil, os.ErrNotExist
		}
		return nil, errRuntimeArtifacts
	}
	file := os.NewFile(uintptr(fd), path)
	version, err := artifactDescriptorVersion(file)
	if err != nil || version.mode&unix.S_IFMT != unix.S_IFREG {
		_ = file.Close()
		return nil, errRuntimeArtifacts
	}
	return file, nil
}

func (c *artifactCapture) preload() error {
	path := c.systemPath(artifactPreload)
	version, err := artifactPathVersion(path)
	if err != nil {
		if _, statErr := os.Lstat(path); !os.IsNotExist(statErr) {
			return errRuntimeArtifacts
		}
		c.lookups = append(c.lookups, artifactLookup{path: path, absent: true})
		c.record("system-preload", "absent")
		return nil
	}
	if version.size != 0 {
		return errRuntimeArtifacts
	}
	file, err := c.captureFile("system-preload", path, 0, false)
	if err != nil || file.version.size != 0 {
		return errRuntimeArtifacts
	}
	return nil
}

func (c *artifactCapture) inventoryPlugins() ([]string, error) {
	var targets []string
	for _, name := range artifactPluginDirs {
		path := c.systemPath(name)
		version, err := artifactPathVersion(path)
		if err != nil {
			if _, statErr := os.Lstat(path); !os.IsNotExist(statErr) {
				return nil, errRuntimeArtifacts
			}
			c.lookups = append(c.lookups, artifactLookup{path: path, absent: true})
			c.record("plugin-directory", name, "absent")
			continue
		}
		canonical, err := filepath.EvalSymlinks(path)
		if err != nil || !c.allowedDependency(canonical) {
			return nil, errRuntimeArtifacts
		}
		c.lookups = append(c.lookups, artifactLookup{path: path, canonical: canonical, version: version})
		if err := c.rememberDirectory(canonical); err != nil {
			return nil, err
		}
		c.record("plugin-directory", name, "present", canonical)
		var entries []os.DirEntry
		err = c.directoryEntries(canonical, func(entry os.DirEntry) error {
			entries = append(entries, entry)
			if len(entries) > c.config.maxFiles {
				return errRuntimeArtifacts
			}
			return nil
		})
		if err != nil {
			return nil, errRuntimeArtifacts
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, entry := range entries {
			filePath := filepath.Join(path, entry.Name())
			file, err := c.captureFile("plugin-entry:"+name+"/"+entry.Name(), filePath, c.config.maxFileBytes, true)
			if err != nil {
				return nil, errRuntimeArtifacts
			}
			if strings.HasSuffix(entry.Name(), ".so") {
				if !file.elf {
					return nil, errRuntimeArtifacts
				}
				targets = append(targets, filePath)
			}
		}
	}
	return targets, nil
}

type artifactResolution struct {
	name    string
	path    string
	virtual bool
}

var artifactMappedLine = regexp.MustCompile(`^([^\s/]+) => (/[^()\r\n]+) \(0x[0-9a-fA-F]+\)$`)
var artifactDirectLine = regexp.MustCompile(`^(/[^()\r\n]+) \(0x[0-9a-fA-F]+\)$`)
var artifactVirtualLine = regexp.MustCompile(`^(linux-vdso\.so\.1|linux-gate\.so\.1) \(0x[0-9a-fA-F]+\)$`)

func parseArtifactLoaderOutput(output []byte) ([]artifactResolution, error) {
	if len(output) == 0 || len(output) > artifactMaxOutput || bytes.IndexByte(output, 0) >= 0 {
		return nil, errRuntimeArtifacts
	}
	var result []artifactResolution
	seen := make(map[string]bool)
	for _, line := range strings.Split(strings.TrimSuffix(string(output), "\n"), "\n") {
		line = strings.TrimSpace(line)
		var entry artifactResolution
		if match := artifactVirtualLine.FindStringSubmatch(line); match != nil {
			entry = artifactResolution{name: match[1], virtual: true}
		} else if match := artifactMappedLine.FindStringSubmatch(line); match != nil {
			entry = artifactResolution{name: match[1], path: match[2]}
		} else if match := artifactDirectLine.FindStringSubmatch(line); match != nil {
			entry = artifactResolution{name: "direct", path: match[1]}
		} else {
			return nil, errRuntimeArtifacts
		}
		if !entry.virtual && (!cleanArtifactPath(entry.path) || strings.Contains(entry.path, " => ") || strings.TrimSpace(entry.path) != entry.path) {
			return nil, errRuntimeArtifacts
		}
		key := entry.name
		if key == "direct" {
			key += ":" + entry.path
		}
		if seen[key] {
			return nil, errRuntimeArtifacts
		}
		seen[key] = true
		result = append(result, entry)
	}
	return result, nil
}

func (c *artifactCapture) resolve(target string) error {
	if err := c.recheck(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(c.ctx, c.config.loaderTimeout)
	defer cancel()
	environment := append(nativeRuntimeEnvironment(), "LD_LIBRARY_PATH="+c.libraryPath)
	output, err := c.config.run(ctx, c.loader, []string{"--list", target}, environment)
	if err != nil || ctx.Err() != nil {
		return errRuntimeArtifacts
	}
	entries, err := parseArtifactLoaderOutput(output)
	if err != nil {
		return err
	}
	c.record("resolution-target", target)
	for index, entry := range entries {
		c.record("resolution", strconv.Itoa(index), entry.name, entry.path, strconv.FormatBool(entry.virtual))
		if !entry.virtual {
			if _, err := c.captureFile("dependency", entry.path, c.config.maxFileBytes, true); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *artifactCapture) recheck() error {
	if c.ctx.Err() != nil {
		return errRuntimeArtifacts
	}
	for _, lookup := range c.lookups {
		if c.ctx.Err() != nil {
			return errRuntimeArtifacts
		}
		if lookup.absent {
			if _, err := os.Lstat(lookup.path); !os.IsNotExist(err) {
				return errRuntimeArtifacts
			}
			continue
		}
		version, err := artifactPathVersion(lookup.path)
		if err != nil || version != lookup.version {
			return errRuntimeArtifacts
		}
		canonical, err := filepath.EvalSymlinks(lookup.path)
		if err != nil || canonical != lookup.canonical {
			return errRuntimeArtifacts
		}
	}
	for path, version := range c.directories {
		if c.ctx.Err() != nil {
			return errRuntimeArtifacts
		}
		current, err := artifactPathVersion(path)
		if err != nil || version != current {
			return errRuntimeArtifacts
		}
	}
	for path, file := range c.files {
		if c.ctx.Err() != nil {
			return errRuntimeArtifacts
		}
		current, err := artifactPathVersion(path)
		if err != nil || file.version != current {
			return errRuntimeArtifacts
		}
	}
	return c.ctx.Err()
}

type artifactBoundedOutput struct {
	mu       sync.Mutex
	buffer   bytes.Buffer
	overflow bool
	cancel   context.CancelFunc
}

func (output *artifactBoundedOutput) Write(data []byte) (int, error) {
	output.mu.Lock()
	defer output.mu.Unlock()
	if len(data) > artifactMaxOutput-output.buffer.Len() {
		output.overflow = true
		output.cancel()
		return 0, errRuntimeArtifacts
	}
	return output.buffer.Write(data)
}

func runArtifactLoader(ctx context.Context, loader string, args, environment []string) ([]byte, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	output := &artifactBoundedOutput{cancel: cancel}
	command := exec.CommandContext(ctx, loader, args...)
	command.Env = append([]string(nil), environment...)
	command.Stdin = nil
	command.Stdout, command.Stderr = output, output
	command.WaitDelay = 100 * time.Millisecond
	if err := command.Run(); err != nil || output.overflow || ctx.Err() != nil {
		return nil, errRuntimeArtifacts
	}
	return output.buffer.Bytes(), nil
}
