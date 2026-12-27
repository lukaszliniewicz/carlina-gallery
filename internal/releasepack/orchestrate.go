package releasepack

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	gitDeadline = 10 * time.Second
	npmDeadline = 15 * time.Minute
	goDeadline  = 10 * time.Minute
	outputLimit = 1 << 20
)

// Command is one closed local process invocation. Production callers supply
// only resolver-selected absolute executable paths and allowlist environments.
type Command struct {
	Dir         string
	Env         []string
	Path        string
	Args        []string
	Stdin       []byte
	Timeout     time.Duration
	OutputLimit int
}

// CommandRunner is the process boundary around the pure packager. Tests can
// assert exact executable paths, environments, deadlines, and ldflags without
// invoking a toolchain.
type CommandRunner interface {
	Run(context.Context, Command) ([]byte, error)
}

// StreamRunner is the closed streaming boundary used only to materialize raw
// committed Git blobs. The consumer owns descriptor-safe decoding/writing.
type StreamRunner interface {
	CommandRunner
	RunStream(context.Context, Command, func(io.Reader) error) error
}

// ExecRunner invokes a local executable without a shell and caps both output
// streams. Linux uses a separate process group for bounded termination; other
// platforms compile the runner but release construction fails closed first.
// Output is never included in returned public errors.
type ExecRunner struct{}

// Provenance is independently observed from the local Git repository rather
// than accepted from an environment variable, command argument, or caller.
type Provenance struct {
	Revision        string
	SourceDateEpoch time.Time
}

// BuildRequest describes process-orchestration inputs. Every build uses a
// fresh immutable snapshot of the clean committed HEAD; callers cannot supply
// a pre-built web directory.
type BuildRequest struct {
	Repository string
	Version    string
	SchemaMin  uint32
	SchemaMax  uint32
	KeyID      string
	KeyFile    string
	Output     string
}

type toolchain struct {
	git string
	npm string
	go_ string
}

// BuildPackage proves local Git provenance, performs closed-environment build
// commands, and delegates descriptor-pinned staging/signing to Package.
func BuildPackage(ctx context.Context, runner CommandRunner, request BuildRequest) (Result, error) {
	if runtime.GOOS != "linux" {
		return Result{}, ErrUnsupported
	}
	if ctx == nil || ctx.Err() != nil || runner == nil || !validBuildRequestPaths(request) {
		return Result{}, ErrInvalidInput
	}
	tools, err := resolveToolchain()
	if err != nil {
		return Result{}, ErrInvalidInput
	}
	workspace, cleanupWorkspace, err := createBuildWorkspace()
	if err != nil {
		return Result{}, ErrInvalidInput
	}
	defer cleanupWorkspace()
	if err := os.Mkdir(filepath.Join(workspace, "npm-cache"), 0o700); err != nil {
		return Result{}, ErrInvalidInput
	}
	if err := os.Mkdir(filepath.Join(workspace, "go-cache"), 0o700); err != nil {
		return Result{}, ErrInvalidInput
	}
	npmUserConfig := filepath.Join(workspace, "npm-user.conf")
	npmGlobalConfig := filepath.Join(workspace, "npm-global.conf")
	for _, config := range []string{npmUserConfig, npmGlobalConfig} {
		file, err := os.OpenFile(config, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return Result{}, ErrInvalidInput
		}
		if err := file.Close(); err != nil {
			return Result{}, ErrInvalidInput
		}
	}
	before, err := inspectProvenance(ctx, runner, tools, request.Repository, workspace)
	if err != nil {
		return Result{}, err
	}
	latest, err := LatestSchemaVersion()
	if err != nil || ValidateSpec(Spec{Version: request.Version, Revision: before.Revision, BuildTime: before.SourceDateEpoch, SchemaMin: request.SchemaMin, SchemaMax: request.SchemaMax, KeyID: request.KeyID}, latest) != nil {
		return Result{}, ErrInvalidInput
	}
	snapshot, err := snapshotHead(ctx, runner, tools, request.Repository, workspace, before.Revision)
	if err != nil {
		return Result{}, err
	}
	after, err := inspectProvenance(ctx, runner, tools, request.Repository, workspace)
	if err != nil || after.Revision != before.Revision || !after.SourceDateEpoch.Equal(before.SourceDateEpoch) {
		return Result{}, ErrInvalidInput
	}
	webDirectory := filepath.Join(snapshot, "web")
	npmEnv := append(cleanEnvironment(before.SourceDateEpoch, workspace, false), "CARLINA_RELEASE_REVISION="+before.Revision)
	npmOptions := []string{"--cache", filepath.Join(workspace, "npm-cache"), "--userconfig", npmUserConfig, "--globalconfig", npmGlobalConfig, "--no-audit", "--no-fund", "--no-update-notifier"}
	if _, err := runner.Run(ctx, Command{Dir: webDirectory, Env: npmEnv, Path: tools.npm, Args: append(append([]string(nil), npmOptions...), "ci"), Timeout: npmDeadline, OutputLimit: outputLimit}); err != nil {
		return Result{}, ErrCommand
	}
	if _, err := runner.Run(ctx, Command{Dir: webDirectory, Env: npmEnv, Path: tools.npm, Args: append(append([]string(nil), npmOptions...), "run", "build"), Timeout: npmDeadline, OutputLimit: outputLimit}); err != nil {
		return Result{}, ErrCommand
	}
	buildTime, err := BuildTimeString(before.SourceDateEpoch)
	if err != nil {
		return Result{}, ErrInvalidInput
	}
	binary := filepath.Join(workspace, "galleryd")
	ldflags := "-s -w -X main.version=" + request.Version + " -X main.commit=" + before.Revision + " -X main.sourceModified=false -X main.buildTime=" + buildTime
	if _, err := runner.Run(ctx, Command{
		Dir: snapshot, Env: cleanEnvironment(before.SourceDateEpoch, workspace, true), Path: tools.go_,
		Args: []string{"build", "-trimpath", "-ldflags", ldflags, "-o", binary, "./cmd/galleryd"}, Timeout: goDeadline, OutputLimit: outputLimit,
	}); err != nil {
		return Result{}, ErrCommand
	}
	return Package(ctx, Request{
		Spec: Spec{Version: request.Version, Revision: before.Revision, BuildTime: before.SourceDateEpoch, SchemaMin: request.SchemaMin, SchemaMax: request.SchemaMax, KeyID: request.KeyID},
		Sources: Sources{
			Galleryd:         binary,
			WebBuild:         filepath.Join(webDirectory, "build"),
			ScriptsDir:       filepath.Join(snapshot, "scripts"),
			ThirdPartyNotice: filepath.Join(snapshot, "internal", "mapruntime", "stylespec", "LICENSE.txt"),
			KeyFile:          request.KeyFile,
		},
		Output: request.Output,
	})
}

func validBuildRequestPaths(request BuildRequest) bool {
	for _, value := range []string{request.Repository, request.KeyFile, request.Output} {
		if value == "" || !validPathText(value) || !filepath.IsAbs(value) || filepath.Clean(value) != value || value == "/" {
			return false
		}
	}
	return true
}

func resolveToolchain() (toolchain, error) {
	git, err := canonicalExecutable("/usr/bin/git")
	if err != nil {
		return toolchain{}, err
	}
	npm, err := canonicalExecutable("/usr/bin/npm")
	if err != nil {
		return toolchain{}, err
	}
	// Release builds run on the build host with its original Go installation.
	// Do not replace this sealed location with caller-controlled PATH lookup.
	//lint:ignore SA1019 The build-host GOROOT is intentional; relocation fails closed via canonicalExecutable.
	goTool, err := canonicalExecutable(filepath.Join(runtime.GOROOT(), "bin", "go"))
	if err != nil {
		return toolchain{}, err
	}
	return toolchain{git: git, npm: npm, go_: goTool}, nil
}

func canonicalExecutable(value string) (string, error) {
	if !filepath.IsAbs(value) || filepath.Clean(value) != value {
		return "", ErrInvalidInput
	}
	canonical, err := filepath.EvalSymlinks(value)
	if err != nil || !filepath.IsAbs(canonical) || filepath.Clean(canonical) != canonical {
		return "", ErrInvalidInput
	}
	info, err := os.Lstat(canonical)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return "", ErrInvalidInput
	}
	return canonical, nil
}

func inspectProvenance(ctx context.Context, runner CommandRunner, tools toolchain, repository, workspace string) (Provenance, error) {
	environment := cleanGitEnvironment(workspace)
	runGit := func(arguments ...string) ([]byte, error) {
		return runner.Run(ctx, Command{Dir: repository, Env: environment, Path: tools.git, Args: gitArguments(repository, arguments...), Timeout: gitDeadline, OutputLimit: outputLimit})
	}
	topLevel, err := runGit("rev-parse", "--show-toplevel")
	if err != nil || string(topLevel) != repository+"\n" {
		return Provenance{}, ErrInvalidInput
	}
	clean, err := runGit("status", "--porcelain=v1", "--untracked-files=all")
	if err != nil || len(clean) != 0 {
		return Provenance{}, ErrInvalidInput
	}
	revisionOutput, err := runGit("rev-parse", "HEAD")
	if err != nil {
		return Provenance{}, ErrInvalidInput
	}
	revision := strings.TrimSuffix(string(revisionOutput), "\n")
	if revision+"\n" != string(revisionOutput) || !revisionPattern.MatchString(revision) {
		return Provenance{}, ErrInvalidInput
	}
	epochOutput, err := runGit("show", "-s", "--format=%ct", "HEAD")
	if err != nil {
		return Provenance{}, ErrInvalidInput
	}
	epochText := strings.TrimSuffix(string(epochOutput), "\n")
	if epochText+"\n" != string(epochOutput) || epochText == "" {
		return Provenance{}, ErrInvalidInput
	}
	seconds, err := strconv.ParseInt(epochText, 10, 64)
	if err != nil || seconds < 0 {
		return Provenance{}, ErrInvalidInput
	}
	return Provenance{Revision: revision, SourceDateEpoch: time.Unix(seconds, 0).UTC()}, nil
}

func cleanEnvironment(epoch time.Time, workspace string, goBuild bool) []string {
	values := []string{
		"PATH=/usr/bin:/bin", "LC_ALL=C", "LANG=C", "TZ=UTC", "GOWORK=off", "GOENV=off", "SOURCE_DATE_EPOCH=" + strconv.FormatInt(epoch.Unix(), 10),
	}
	if goBuild {
		values = append(values, "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64", "GOCACHE="+filepath.Join(workspace, "go-cache"), "GOMODCACHE="+filepath.Join(workspace, "go-mod-cache"), "GOPATH="+filepath.Join(workspace, "go-path"))
	}
	return values
}

func cleanGitEnvironment(workspace string) []string {
	values := cleanEnvironment(time.Unix(0, 0).UTC(), workspace, false)
	return append(values, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
}

func gitArguments(repository string, arguments ...string) []string {
	prefix := []string{"--no-replace-objects", "-c", "core.attributesfile=/dev/null", "-c", "core.autocrlf=false", "-c", "core.eol=lf", "-C", repository}
	return append(prefix, arguments...)
}
