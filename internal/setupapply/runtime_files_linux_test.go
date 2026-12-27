//go:build linux

package setupapply

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

func TestRenderRuntimeFilesDeterministicAndConfigValid(t *testing.T) {
	plan, _, _ := newRuntimeFixture(t, "https://gallery.example.test")
	rendered, err := RenderRuntimeFiles(plan)
	if err != nil {
		t.Fatalf("RenderRuntimeFiles() error = %v", err)
	}
	again, err := RenderRuntimeFiles(plan)
	if err != nil || string(rendered.Environment) != string(again.Environment) || len(rendered.Units) != len(again.Units) {
		t.Fatalf("render was not deterministic: %v", err)
	}
	values := parseRuntimeEnvironment(t, rendered.Environment)
	if got := runtimeEnvironmentKeys(t, rendered.Environment); strings.Join(got, "\x00") != strings.Join([]string{
		"CARLINA_ENVIRONMENT", "CARLINA_HTTP_ADDRESS", "CARLINA_PUBLIC_URL", "CARLINA_WEB_DIRECTORY",
		"CARLINA_DERIVATIVE_DIRECTORY", "CARLINA_DERIVATIVE_STORE_KEY", "CARLINA_DERIVATIVE_MAX_BYTES",
		"CARLINA_MANAGED_ORIGINAL_DIRECTORY", "CARLINA_MANAGED_ORIGINAL_STORE_KEY", "CARLINA_MANAGED_ORIGINAL_MAX_BYTES",
		"CARLINA_BROWSER_UPLOAD_MAX_BYTES", "CARLINA_BROWSER_UPLOAD_SPOOL_DIRECTORY", "CARLINA_BROWSER_UPLOAD_CHUNK_THRESHOLD",
		"CARLINA_BROWSER_UPLOAD_TIMEOUT", "CARLINA_BROWSER_UPLOAD_CONCURRENCY",
		"CARLINA_DATABASE_URL", "CARLINA_DATABASE_MAX_CONNECTIONS", "CARLINA_DATABASE_MIN_CONNECTIONS", "CARLINA_DATABASE_CONNECT_TIMEOUT", "CARLINA_DATABASE_HEALTH_TIMEOUT",
		"CARLINA_CREDENTIAL_KEY_FILE", "CARLINA_CREDENTIAL_KEY_ID", "CARLINA_CREDENTIAL_PREVIOUS_KEYS_FILE", "CARLINA_CREDENTIAL_AUTHORITY_TIMEOUT",
		"CARLINA_MAP_PROFILE", "CARLINA_LOG_FORMAT", "CARLINA_AUTH_COOKIE_SECURE", "CARLINA_AUTH_SESSION_IDLE_TIMEOUT", "CARLINA_AUTH_SESSION_ABSOLUTE_TIMEOUT",
		"CARLINA_AUTH_MAP_FILTER_TTL", "CARLINA_AUTH_PASSWORD_CONCURRENCY", "CARLINA_AUTH_LOGIN_FAILURE_LIMIT", "CARLINA_AUTH_LOGIN_LOCK_DURATION",
		"CARLINA_HTTP_READ_HEADER_TIMEOUT", "CARLINA_HTTP_READ_TIMEOUT", "CARLINA_HTTP_WRITE_TIMEOUT", "CARLINA_HTTP_IDLE_TIMEOUT", "CARLINA_SHUTDOWN_TIMEOUT",
		"CARLINA_EMBEDDING_MAX_IMAGE_BYTES", "CARLINA_EMBEDDING_PROBE_INTERVAL", "CARLINA_SEMANTIC_SEARCH_PER_MINUTE", "CARLINA_SEMANTIC_SEARCH_CONCURRENCY",
		"CARLINA_SOURCE_ORIGINAL_TIMEOUT", "CARLINA_SOURCE_ORIGINAL_MAX_BYTES", "CARLINA_NEXTCLOUD_REQUEST_TIMEOUT", "CARLINA_NEXTCLOUD_ORIGINAL_TIMEOUT",
		"CARLINA_NEXTCLOUD_ORIGINAL_MAX_BYTES", "CARLINA_NEXTCLOUD_REMOTE_CONCURRENCY", "CARLINA_NEXTCLOUD_CLEANUP_INTERVAL", "CARLINA_NEXTCLOUD_RECONCILE_INTERVAL",
		"CARLINA_NEXTCLOUD_SCHEDULER_INTERVAL", "CARLINA_NEXTCLOUD_SCHEDULE_BATCH",
	}, "\x00") {
		t.Fatalf("environment key order = %#v", got)
	}
	if values["CARLINA_ENVIRONMENT"] != "production" || values["CARLINA_AUTH_COOKIE_SECURE"] != "true" ||
		values["CARLINA_HTTP_ADDRESS"] != "127.0.0.1:8080" || values["CARLINA_LOG_FORMAT"] != "json" ||
		values["CARLINA_MAP_PROFILE"] != "disabled" {
		t.Fatalf("unexpected rendered environment: %#v", values)
	}
	if values["CARLINA_WEB_DIRECTORY"] != filepath.Join(plan.Authority.Installation.CurrentReleaseLink, "web") {
		t.Fatalf("runtime web directory = %q", values["CARLINA_WEB_DIRECTORY"])
	}
	if values["CARLINA_BROWSER_UPLOAD_SPOOL_DIRECTORY"] != filepath.Join(plan.Authority.Installation.StagingRoot, "browser-uploads") {
		t.Fatalf("runtime upload spool directory = %q", values["CARLINA_BROWSER_UPLOAD_SPOOL_DIRECTORY"])
	}
	if _, err := config.LoadWithLookup(func(key string) (string, bool) { value, exists := values[key]; return value, exists }); err != nil {
		t.Fatalf("rendered environment did not pass config parser: %v", err)
	}
	for _, forbidden := range []string{
		"CARLINA_NEXTCLOUD_URL", "CARLINA_LOCAL_SOURCE_ROOTS_FILE", "CARLINA_EMBEDDING_CONFIG_FILE",
		"CARLINA_OPENAI_BASE_URL", "CARLINA_OPENAI_API_KEY", "CARLINA_OPENAI_MODEL", "CARLINA_VERTEX_PROJECT",
	} {
		if _, exists := values[forbidden]; exists {
			t.Fatalf("forbidden runtime variable %s was rendered", forbidden)
		}
	}
	if len(rendered.Units) != 4 {
		t.Fatalf("unit count = %d", len(rendered.Units))
	}
	for index, name := range runtimeUnitNames {
		if rendered.Units[index].Name != name || strings.Contains(rendered.Units[index].Name, "embedding") {
			t.Fatalf("units[%d] = %#v", index, rendered.Units[index])
		}
		if !strings.Contains(string(rendered.Units[index].Contents), "SystemCallArchitectures=native") {
			t.Fatalf("unit %s lost SystemCallArchitectures hardening", name)
		}
	}
	for _, unit := range rendered.Units {
		contents := string(unit.Contents)
		if !strings.Contains(contents, "[Install]\nWantedBy=multi-user.target\n") {
			t.Fatalf("unit %s lost baseline enablement: %s", unit.Name, contents)
		}
	}
	document := plan.Authority.Installation
	for _, unit := range rendered.Units[:3] {
		if !strings.Contains(string(unit.Contents), "RequiresMountsFor="+document.DataRoot) || !strings.Contains(string(unit.Contents), "ReadWritePaths="+document.DataRoot) {
			t.Fatalf("unit %s did not use custom data root: %s", unit.Name, unit.Contents)
		}
	}
	credential := string(rendered.Units[3].Contents)
	if strings.Contains(credential, "RequiresMountsFor=") || strings.Contains(credential, "ReadWritePaths=") {
		t.Fatalf("credential worker was not database-only: %s", credential)
	}
	media := string(rendered.Units[2].Contents)
	if !strings.Contains(media, "/opt/carlina-media-stack/prefix/vips-8.18.5-jxl-0.12.0-libraw-0.22.2-tiff-deepzoom-raw-exif-v1-header-v1-render-v1/bin/carlina-vips") ||
		!strings.Contains(media, "--vipsheader-command") {
		t.Fatalf("media wrapper path missing: %s", media)
	}
}

func TestRenderRuntimeFilesRejectsUnsafeInterpolatedPathsBeforeWriting(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*setup.InstallationDocument)
	}{
		{name: "data root percent", mutate: func(document *setup.InstallationDocument) { setRuntimeDataRoot(document, "/srv/nc%gallery") }},
		{name: "data root whitespace", mutate: func(document *setup.InstallationDocument) { setRuntimeDataRoot(document, "/srv/nc gallery") }},
		{name: "current release percent", mutate: func(document *setup.InstallationDocument) {
			document.CurrentReleaseLink = "/opt/carlina%gallery/current"
		}},
		{name: "environment control", mutate: func(document *setup.InstallationDocument) {
			document.EnvironmentFile = "/etc/carlina\ngallery/galleryd.env"
		}},
		{name: "media root whitespace", mutate: func(document *setup.InstallationDocument) { document.MediaStackRoot = "/opt/carlina media" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan, config, _ := newRuntimeFixture(t, "https://gallery.example.test")
			document := plan.Authority.Installation
			test.mutate(&document)
			sealed, err := setup.SealInstallationDocument(document)
			if err != nil {
				t.Fatalf("fixture path was rejected before renderer validation: %v", err)
			}
			plan.Authority.Installation = sealed
			if _, err := RenderRuntimeFiles(plan); !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("RenderRuntimeFiles() error=%v", err)
			}
			if _, err := convergeRuntimeFilesWithConfig(context.Background(), plan, config); !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("ConvergeRuntimeFiles() error=%v", err)
			}
			if _, statErr := os.Lstat(plan.Authority.Installation.EnvironmentFile); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("unsafe render wrote environment: %v", statErr)
			}
		})
	}
}

func TestRuntimeOriginsRejectAmbiguityAndSupportIPv6(t *testing.T) {
	address, environment, secure, err := runtimeOrigins("http://[::1]:8091", "https://gallery.example.test")
	if err != nil || address != "[::1]:8091" || environment != "production" || !secure {
		t.Fatalf("IPv6 runtime origins = %q %q %v %v", address, environment, secure, err)
	}
	address, environment, secure, err = runtimeOrigins("http://127.0.0.1:8088", "http://127.0.0.1:8088")
	if err != nil || address != "127.0.0.1:8088" || environment != "development" || secure {
		t.Fatalf("loopback development origins = %q %q %v %v", address, environment, secure, err)
	}
	for _, test := range []struct{ listen, public string }{
		{"https://127.0.0.1:8088", "https://gallery.example.test"},
		{"http://0.0.0.0:8088", "https://gallery.example.test"},
		{"http://127.0.0.1:8088/path", "https://gallery.example.test"},
		{"http://127.0.0.1", "https://gallery.example.test"},
		{"http://127.0.0.1:80", "https://gallery.example.test"},
		{"http://127.0.0.1:8088", "http://gallery.example.test:8088"},
		{"http://127.0.0.1:8088", "https://gallery.example.test/path"},
	} {
		if _, _, _, err := runtimeOrigins(test.listen, test.public); err == nil {
			t.Fatalf("accepted ambiguous origin pair %#v", test)
		}
	}
}

func TestRenderedRuntimeUnitsPassSystemdAnalyzeVerifyWhenAvailable(t *testing.T) {
	analyzer, err := exec.LookPath("systemd-analyze")
	if err != nil {
		t.Skip("systemd-analyze is unavailable")
	}
	plan, _, _ := newRuntimeFixture(t, "https://gallery.example.test")
	rendered, err := RenderRuntimeFiles(plan)
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	environmentFile := filepath.Join(directory, runtimeEnvironmentName)
	if err := os.WriteFile(environmentFile, rendered.Environment, runtimeEnvironmentMode); err != nil {
		t.Fatal(err)
	}
	paths := make([]string, 0, len(rendered.Units))
	for _, unit := range rendered.Units {
		contents := string(unit.Contents)
		contents = strings.Replace(contents, "EnvironmentFile="+plan.Authority.Installation.EnvironmentFile, "EnvironmentFile="+environmentFile, 1)
		contents = replaceRuntimeUnitLine(t, contents, "ExecStart=", "ExecStart=/bin/true")
		contents = strings.Replace(contents, "User=nc-gallery", "User=root", 1)
		contents = strings.Replace(contents, "Group=nc-gallery", "Group=root", 1)
		path := filepath.Join(directory, unit.Name)
		if err := os.WriteFile(path, []byte(contents), runtimeUnitMode); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}
	command := exec.Command(analyzer, append([]string{"verify", "--no-pager"}, paths...)...)
	command.Env = []string{"LC_ALL=C", "LANG=C", "PATH=/usr/bin:/bin"}
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("systemd-analyze verify rejected safe rendered units: %v\n%s", err, output)
	}
}

func replaceRuntimeUnitLine(t *testing.T, contents, prefix, replacement string) string {
	t.Helper()
	lines := strings.Split(contents, "\n")
	for index, line := range lines {
		if strings.HasPrefix(line, prefix) {
			lines[index] = replacement
			return strings.Join(lines, "\n")
		}
	}
	t.Fatalf("missing unit directive %q", prefix)
	return ""
}

func TestConvergeRuntimeFilesCreateUpdateRerunAndResume(t *testing.T) {
	plan, config, anchor := newRuntimeFixture(t, "https://gallery.example.test")
	result, err := convergeRuntimeFilesWithConfig(context.Background(), plan, config)
	if err != nil || result != allRuntimeStatus(RuntimeStatusCreated) {
		t.Fatalf("initial runtime result=%#v err=%v", result, err)
	}
	assertRuntimeArtifacts(t, plan, anchor)
	result, err = convergeRuntimeFilesWithConfig(context.Background(), plan, config)
	if err != nil || result != allRuntimeStatus(RuntimeStatusUnchanged) {
		t.Fatalf("rerun runtime result=%#v err=%v", result, err)
	}

	updated := withRuntimePublicOrigin(t, plan, "http://127.0.0.1:8088")
	result, err = convergeRuntimeFilesWithConfig(context.Background(), updated, config)
	if err != nil || result.Environment != RuntimeStatusUpdated || result.APIUnit != RuntimeStatusUnchanged ||
		result.SourceWorkerUnit != RuntimeStatusUnchanged || result.MediaWorkerUnit != RuntimeStatusUnchanged || result.CredentialUnit != RuntimeStatusUnchanged {
		t.Fatalf("environment update result=%#v err=%v", result, err)
	}

	plan, config, _ = newRuntimeFixture(t, "https://gallery.example.test")
	renameCalls := 0
	config.renameNoReplace = func(oldDirectory int, oldName string, newDirectory int, newName string) error {
		renameCalls++
		if renameCalls == 3 {
			return unix.EIO
		}
		return renameNoReplace(oldDirectory, oldName, newDirectory, newName)
	}
	_, err = convergeRuntimeFilesWithConfig(context.Background(), plan, config)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("partial failure error = %v", err)
	}
	config.renameNoReplace = renameNoReplace
	result, err = convergeRuntimeFilesWithConfig(context.Background(), plan, config)
	if err != nil || result.Environment != RuntimeStatusUnchanged || result.APIUnit != RuntimeStatusUnchanged ||
		result.SourceWorkerUnit != RuntimeStatusCreated || result.MediaWorkerUnit != RuntimeStatusCreated || result.CredentialUnit != RuntimeStatusCreated {
		t.Fatalf("partial resume result=%#v err=%v", result, err)
	}
}

func TestConvergeRuntimeFilesRejectsUnsafeArtifactsAndRecoversDurability(t *testing.T) {
	for _, test := range []struct {
		name  string
		setup func(t *testing.T, plan InitialPlan, config runtimeFilesConfig)
		want  error
	}{
		{
			name: "environment symlink",
			setup: func(t *testing.T, plan InitialPlan, _ runtimeFilesConfig) {
				t.Helper()
				if err := os.Symlink("other", plan.Authority.Installation.EnvironmentFile); err != nil {
					t.Fatal(err)
				}
			}, want: ErrUnsafe,
		},
		{
			name: "unit fifo",
			setup: func(t *testing.T, plan InitialPlan, _ runtimeFilesConfig) {
				t.Helper()
				if err := unix.Mkfifo(filepath.Join(plan.Authority.Installation.UnitDirectory, runtimeAPIUnitName), runtimeUnitMode); err != nil {
					t.Fatal(err)
				}
			}, want: ErrUnsafe,
		},
		{
			name: "environment wrong mode",
			setup: func(t *testing.T, plan InitialPlan, _ runtimeFilesConfig) {
				t.Helper()
				if err := os.WriteFile(plan.Authority.Installation.EnvironmentFile, []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
			}, want: ErrConflict,
		},
		{
			name: "unsafe unit parent",
			setup: func(t *testing.T, plan InitialPlan, _ runtimeFilesConfig) {
				t.Helper()
				if err := os.Chmod(plan.Authority.Installation.UnitDirectory, 0o777); err != nil {
					t.Fatal(err)
				}
			}, want: ErrUnsafe,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan, config, _ := newRuntimeFixture(t, "https://gallery.example.test")
			test.setup(t, plan, config)
			_, err := convergeRuntimeFilesWithConfig(context.Background(), plan, config)
			if !errors.Is(err, test.want) {
				t.Fatalf("unsafe runtime artifact error=%v want=%v", err, test.want)
			}
		})
	}

	t.Run("write failure removes temporary before publication", func(t *testing.T) {
		plan, config, _ := newRuntimeFixture(t, "https://gallery.example.test")
		config.write = func(*os.File, []byte) error { return errors.New("private write failure") }
		_, err := convergeRuntimeFilesWithConfig(context.Background(), plan, config)
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("write failure error = %v", err)
		}
		if _, statErr := os.Lstat(plan.Authority.Installation.EnvironmentFile); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("write failure published environment: %v", statErr)
		}
		entries, readErr := os.ReadDir(filepath.Dir(plan.Authority.Installation.EnvironmentFile))
		if readErr != nil || len(entries) != 0 {
			t.Fatalf("write failure left temporary: %v %#v", readErr, entries)
		}
	})

	plan, config, _ := newRuntimeFixture(t, "https://gallery.example.test")
	config.syncDirectory = func(int) error { return errors.New("private parent fsync failure") }
	_, err := convergeRuntimeFilesWithConfig(context.Background(), plan, config)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("post-rename parent sync error = %v", err)
	}
	if _, statErr := os.Lstat(plan.Authority.Installation.EnvironmentFile); statErr != nil {
		t.Fatalf("published environment missing after sync failure: %v", statErr)
	}
	config.syncDirectory = unix.Fsync
	result, err := convergeRuntimeFilesWithConfig(context.Background(), plan, config)
	if err != nil || result.Environment != RuntimeStatusUnchanged || result.APIUnit != RuntimeStatusCreated {
		t.Fatalf("durability resume result=%#v err=%v", result, err)
	}
}

func TestConvergeRuntimeFilesRejectsInvalidRootAndCancellationBeforeWriting(t *testing.T) {
	tests := []struct {
		name   string
		adjust func(*InitialPlan, *runtimeFilesConfig)
		ctx    context.Context
		want   error
	}{
		{name: "root", adjust: func(_ *InitialPlan, config *runtimeFilesConfig) {
			config.requireRoot = true
			config.isRoot = func() bool { return false }
		}, ctx: context.Background(), want: ErrUnavailable},
		{name: "invalid plan", adjust: func(plan *InitialPlan, _ *runtimeFilesConfig) { plan.Authority.Installation.Digest = "invalid" }, ctx: context.Background(), want: ErrInvalidInput},
		{name: "canceled", adjust: func(_ *InitialPlan, _ *runtimeFilesConfig) {}, ctx: canceledRuntimeContext(), want: ErrUnavailable},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			plan, config, _ := newRuntimeFixture(t, "https://gallery.example.test")
			test.adjust(&plan, &config)
			_, err := convergeRuntimeFilesWithConfig(test.ctx, plan, config)
			if !errors.Is(err, test.want) {
				t.Fatalf("runtime gate error=%v want=%v", err, test.want)
			}
			if _, statErr := os.Lstat(plan.Authority.Installation.EnvironmentFile); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("gate created environment: %v", statErr)
			}
		})
	}
}

func newRuntimeFixture(t *testing.T, publicOrigin string) (InitialPlan, runtimeFilesConfig, string) {
	t.Helper()
	anchor := t.TempDir()
	input, _ := testInputAndConfigAt(t, anchor)
	document := input.Installation
	document.EnvironmentFile = filepath.Join(anchor, "etc", "carlina-gallery", runtimeEnvironmentName)
	document.UnitDirectory = filepath.Join(anchor, "etc", "systemd", "system")
	document.CurrentReleaseLink = filepath.Join(anchor, "opt", "carlina-gallery", "current")
	document.MediaStackRoot = "/opt/carlina-media-stack"
	document.PublicOrigin = publicOrigin
	sealed, err := setup.SealInstallationDocument(document)
	if err != nil {
		t.Fatal(err)
	}
	input.Installation = sealed
	for _, parent := range []string{filepath.Dir(document.EnvironmentFile), document.UnitDirectory} {
		if err := os.MkdirAll(parent, configurationDirectoryMode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(parent, configurationDirectoryMode); err != nil {
			t.Fatal(err)
		}
	}
	lockPath := filepath.Join(anchor, "runtime.lock")
	temporary := 0
	config := runtimeFilesConfig{
		isRoot: func() bool { return true }, anchor: anchor, root: owner{uid: os.Geteuid(), gid: os.Getegid()},
		acquireLock: func(context.Context) (*os.File, error) { return os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600) },
		write:       writeAll, syncFile: unix.Fsync, syncDirectory: unix.Fsync, renameNoReplace: renameNoReplace, renameReplace: unix.Renameat,
		temporaryName: func() (string, error) { temporary++; return ".runtime-test-" + string(rune('a'+temporary)), nil },
	}
	return InitialPlan{Authority: input}, config, anchor
}

func withRuntimePublicOrigin(t *testing.T, plan InitialPlan, publicOrigin string) InitialPlan {
	t.Helper()
	document := plan.Authority.Installation
	document.PublicOrigin = publicOrigin
	sealed, err := setup.SealInstallationDocument(document)
	if err != nil {
		t.Fatal(err)
	}
	plan.Authority.Installation = sealed
	return plan
}

func setRuntimeDataRoot(document *setup.InstallationDocument, root string) {
	document.DataRoot = root
	document.ManagedOriginalsRoot = filepath.Join(root, "managed-originals")
	document.DerivativesRoot = filepath.Join(root, "derivatives")
	document.StagingRoot = filepath.Join(root, "staging")
	document.QuarantineRoot = filepath.Join(root, "quarantine")
	document.BackupRoot = filepath.Join(root, "backups")
}

func parseRuntimeEnvironment(t *testing.T, rendered []byte) map[string]string {
	t.Helper()
	values := make(map[string]string)
	for _, line := range strings.Split(strings.TrimSuffix(string(rendered), "\n"), "\n") {
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 || parts[0] == "" {
			t.Fatalf("invalid environment line %q", line)
		}
		if _, exists := values[parts[0]]; exists {
			t.Fatalf("duplicate environment key %q", parts[0])
		}
		values[parts[0]] = parts[1]
	}
	return values
}

func runtimeEnvironmentKeys(t *testing.T, rendered []byte) []string {
	t.Helper()
	keys := make([]string, 0)
	for _, line := range strings.Split(strings.TrimSuffix(string(rendered), "\n"), "\n") {
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			t.Fatalf("invalid environment line %q", line)
		}
		keys = append(keys, parts[0])
	}
	return keys
}

func assertRuntimeArtifacts(t *testing.T, plan InitialPlan, anchor string) {
	t.Helper()
	rendered, err := RenderRuntimeFiles(plan)
	if err != nil {
		t.Fatal(err)
	}
	artifacts, err := runtimeArtifacts(plan, rendered)
	if err != nil {
		t.Fatal(err)
	}
	for _, artifact := range artifacts {
		contents, err := os.ReadFile(artifact.path)
		if err != nil || string(contents) != string(artifact.bytes) {
			t.Fatalf("runtime artifact %s contents=%q err=%v", artifact.name, contents, err)
		}
		info, err := os.Lstat(artifact.path)
		if err != nil || !info.Mode().IsRegular() || uint32(info.Mode().Perm()) != artifact.mode {
			t.Fatalf("runtime artifact %s mode=%#o err=%v", artifact.name, info.Mode(), err)
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || int(stat.Uid) != os.Geteuid() || int(stat.Gid) != os.Getegid() {
			t.Fatalf("runtime artifact %s owner=%#v", artifact.name, info.Sys())
		}
		if !strings.HasPrefix(artifact.path, anchor+"/") {
			t.Fatalf("runtime artifact escaped test anchor: %s", artifact.path)
		}
	}
}

func allRuntimeStatus(status RuntimeStatus) RuntimeFilesResult {
	return RuntimeFilesResult{Environment: status, APIUnit: status, SourceWorkerUnit: status, MediaWorkerUnit: status, CredentialUnit: status}
}

func canceledRuntimeContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

func TestManagedCPURuntimeConvergesOnlySelectedSixUnits(t *testing.T) {
	plan, config, _ := newRuntimeFixture(t, "https://gallery.example.test")
	document := plan.Authority.Installation
	document.LocalAI = true
	var err error
	plan.Authority.Installation, err = setup.SealInstallationDocument(document)
	if err != nil {
		t.Fatal(err)
	}
	first, err := convergeRuntimeFilesWithConfig(context.Background(), plan, config)
	if err != nil {
		t.Fatal(err)
	}
	if first.ModelUnit != RuntimeStatusCreated || first.EmbeddingWorkerUnit != RuntimeStatusCreated {
		t.Fatal("optional units not created")
	}
	second, err := convergeRuntimeFilesWithConfig(context.Background(), plan, config)
	if err != nil {
		t.Fatal(err)
	}
	if second.ModelUnit != RuntimeStatusUnchanged || second.EmbeddingWorkerUnit != RuntimeStatusUnchanged {
		t.Fatal("optional units not preserved")
	}
	entries, err := os.ReadDir(document.UnitDirectory)
	if err != nil || len(entries) != 6 {
		t.Fatal("wrong selected runtime inventory")
	}
}
