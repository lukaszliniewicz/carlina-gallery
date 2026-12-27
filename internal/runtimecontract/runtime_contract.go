// Package runtimecontract owns the pure, deterministic runtime projection
// shared by setup application and read-only setup inspection. It consumes only
// sealed installation authority; it has no host, release-tree, or setupapply
// dependency.
package runtimecontract

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mediaruntime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

const (
	// ContractID is the sole signed release/runtime contract accepted by this
	// deterministic renderer and by setup inspection. Version 5 retains the
	// v3 privileged database-initialize protocol and source-worker lifecycle,
	// and adds the installation-sealed optional managed CPU runtime.
	// No legacy renderer compatibility is provided.
	ContractID = setup.ReleaseRuntimeContractV5

	EnvironmentFileName      = "galleryd.env"
	APIUnitName              = "carlina-gallery.service"
	SourceWorkerUnitName     = "carlina-gallery-source-worker.service"
	MediaWorkerUnitName      = "carlina-gallery-media-worker.service"
	CredentialWorkerUnitName = "carlina-gallery-credential-worker.service"
	ModelUnitName            = "carlina-openclip.service"
	EmbeddingWorkerUnitName  = "carlina-gallery-embedding-worker.service"

	// MediaStackIdentity is the exact qualified private media prefix carried by
	// the supported runtime contract and required by signed release admission.
	// It is intentionally one identity rather than a negotiable media profile.
	MediaStackIdentity = mediaruntime.MediaStackIdentity
)

var (
	// ErrInvalidDocument is deliberately value-free: callers must not surface
	// unsealed authority or unsafe interpolated paths through this pure layer.
	ErrInvalidDocument = errors.New("invalid runtime installation document")

	unitNames = [...]string{
		APIUnitName,
		SourceWorkerUnitName,
		MediaWorkerUnitName,
		CredentialWorkerUnitName,
	}
	initialBaselineLifecycleUnitIndexes = [...]int{0, 1, 2, 3}
)

// Unit is one fixed baseline systemd unit projection.
type Unit struct {
	Name     string
	Contents []byte
}

// InitialLifecyclePolicy is the complete closed generation-zero systemd
// lifecycle policy. It contains no caller-selected unit or action; the source
// worker is safe to run before a grant exists: it resolves database authority
// and idles until a source binding becomes schedulable.
type InitialLifecyclePolicy struct {
	RequiredUnitNames []string
}

// MediaStackCommands is the fixed absolute private wrapper surface derived
// from sealed installation authority. It contains no caller-selected command
// or helper name.
type MediaStackCommands struct {
	VIPS               string
	VIPSHeader         string
	LibRawCapabilities string
}

// Files is the closed deterministic runtime projection. The environment and
// units are in stable order; callers receive independent byte slices.
type Files struct {
	Environment []byte
	Units       []Unit
}

// UnitNames returns the fixed baseline unit names in render order.
func UnitNames() []string {
	return append([]string(nil), unitNames[:]...)
}

// UnitNamesFor derives the closed service set only from sealed authority.
func UnitNamesFor(document setup.InstallationDocument) ([]string, error) {
	if _, err := setup.MarshalInstallationDocument(document); err != nil {
		return nil, ErrInvalidDocument
	}
	names := UnitNames()
	if document.LocalAI {
		names = append(names, ModelUnitName, EmbeddingWorkerUnitName)
	}
	return names, nil
}

// InitialBaselineLifecycleUnitsFor returns the selected installation's units.
func InitialBaselineLifecycleUnitsFor(document setup.InstallationDocument) ([]string, error) {
	return UnitNamesFor(document)
}

// InitialBaselineLifecyclePolicy returns a defensive copy of the one initial
// lifecycle policy derived from the four fixed unit definitions.
func InitialBaselineLifecyclePolicy() InitialLifecyclePolicy {
	required := make([]string, 0, len(initialBaselineLifecycleUnitIndexes))
	for _, index := range initialBaselineLifecycleUnitIndexes {
		required = append(required, unitNames[index])
	}
	return InitialLifecyclePolicy{RequiredUnitNames: required}
}

// InitialBaselineLifecycleUnits returns the fixed initial-profile services
// which must be enabled and active. The source worker is included and remains
// idle when no active source binding exists, avoiding a privileged lifecycle
// handoff after browser-managed connector pairing.
func InitialBaselineLifecycleUnits() []string {
	return InitialBaselineLifecyclePolicy().RequiredUnitNames
}

// QualifiedMediaStackCommands derives the only supported private media
// wrappers from a sealed installation document. The paths are suitable for
// deterministic unit rendering and the bounded activation-time quick probe.
func QualifiedMediaStackCommands(document setup.InstallationDocument) (MediaStackCommands, error) {
	if _, err := setup.MarshalInstallationDocument(document); err != nil || !safePath(document.MediaStackRoot) {
		return MediaStackCommands{}, ErrInvalidDocument
	}
	bin := filepath.Join(document.MediaStackRoot, "prefix", MediaStackIdentity, "bin")
	if !safePath(bin) || !strings.HasPrefix(bin, document.MediaStackRoot+"/") {
		return MediaStackCommands{}, ErrInvalidDocument
	}
	return MediaStackCommands{
		VIPS:               filepath.Join(bin, "carlina-vips"),
		VIPSHeader:         filepath.Join(bin, "carlina-vipsheader"),
		LibRawCapabilities: filepath.Join(bin, "carlina-libraw-capabilities"),
	}, nil
}

// Render produces the one supported runtime contract from sealed installation
// authority. HTTPS public origins select production/Secure cookies; a canonical
// loopback HTTP public origin selects development/insecure cookies. The source
// worker is enabled with the other baseline services and idles until a source
// binding exists; connector and root authority remain database/file backed.
func Render(document setup.InstallationDocument) (Files, error) {
	if _, err := setup.MarshalInstallationDocument(document); err != nil || !safeRenderedPaths(document) ||
		filepath.Base(document.EnvironmentFile) != EnvironmentFileName || filepath.Dir(document.EnvironmentFile) == "." ||
		!filepath.IsAbs(document.EnvironmentFile) || !filepath.IsAbs(document.UnitDirectory) || filepath.Clean(document.UnitDirectory) != document.UnitDirectory {
		return Files{}, ErrInvalidDocument
	}
	listenAddress, environment, secureCookies, err := RuntimeOrigins(document.ListenOrigin, document.PublicOrigin)
	if err != nil {
		return Files{}, ErrInvalidDocument
	}
	mediaCommands, err := QualifiedMediaStackCommands(document)
	if err != nil {
		return Files{}, ErrInvalidDocument
	}
	return Files{Environment: renderEnvironment(document, listenAddress, environment, secureCookies), Units: renderUnits(document, mediaCommands)}, nil
}

// RuntimeOrigins is exported only for compatibility wrappers and focused pure
// tests. It accepts no host-derived mode or address beyond sealed origins.
func RuntimeOrigins(listenOrigin, publicOrigin string) (string, string, bool, error) {
	listenAddress, err := loopbackListenAddress(listenOrigin)
	if err != nil {
		return "", "", false, err
	}
	public, err := url.Parse(publicOrigin)
	if err != nil || public.String() != publicOrigin || public.Scheme == "" || public.Host == "" || public.User != nil ||
		public.RawQuery != "" || public.Fragment != "" || public.Path != "" || public.RawPath != "" {
		return "", "", false, fmt.Errorf("invalid public origin")
	}
	switch public.Scheme {
	case "https":
		if public.Hostname() == "" {
			return "", "", false, fmt.Errorf("invalid public origin")
		}
		return listenAddress, "production", true, nil
	case "http":
		if _, err := loopbackListenAddress(publicOrigin); err != nil {
			return "", "", false, err
		}
		return listenAddress, "development", false, nil
	default:
		return "", "", false, fmt.Errorf("invalid public origin")
	}
}

func safeRenderedPaths(document setup.InstallationDocument) bool {
	for _, path := range []string{
		document.EnvironmentFile, document.UnitDirectory, document.CurrentReleaseLink, document.MediaStackRoot,
		document.DataRoot, document.DerivativesRoot, document.ManagedOriginalsRoot, document.StagingRoot,
		document.ActiveKeyFile, document.PreviousKeyManifestFile,
	} {
		if !safePath(path) {
			return false
		}
	}
	return true
}

func safePath(path string) bool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return false
	}
	for _, character := range path {
		if !(character == '/' || character == '.' || character == '_' || character == '-' ||
			(character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') || (character >= '0' && character <= '9')) {
			return false
		}
	}
	return true
}

func loopbackListenAddress(origin string) (string, error) {
	parsed, err := url.Parse(origin)
	if err != nil || parsed.String() != origin || parsed.Scheme != "http" || parsed.User != nil || parsed.RawQuery != "" ||
		parsed.Fragment != "" || parsed.Path != "" || parsed.RawPath != "" || parsed.Host == "" {
		return "", fmt.Errorf("invalid loopback origin")
	}
	host := parsed.Hostname()
	portText := parsed.Port()
	if host == "" || portText == "" || (host != "127.0.0.1" && host != "::1") || strings.Contains(host, "%") {
		return "", fmt.Errorf("invalid loopback origin")
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 || port == 80 || strconv.Itoa(port) != portText || parsed.Host != net.JoinHostPort(host, portText) {
		return "", fmt.Errorf("invalid loopback origin")
	}
	return net.JoinHostPort(host, portText), nil
}

func renderEnvironment(document setup.InstallationDocument, listenAddress, environment string, secureCookies bool) []byte {
	values := [][2]string{
		{"CARLINA_ENVIRONMENT", environment},
		{"CARLINA_HTTP_ADDRESS", listenAddress},
		{"CARLINA_PUBLIC_URL", document.PublicOrigin},
		{"CARLINA_WEB_DIRECTORY", filepath.Join(document.CurrentReleaseLink, "web")},
		{"CARLINA_DERIVATIVE_DIRECTORY", document.DerivativesRoot},
		{"CARLINA_DERIVATIVE_STORE_KEY", "derivatives"},
		{"CARLINA_DERIVATIVE_MAX_BYTES", "536870912"},
		{"CARLINA_MANAGED_ORIGINAL_DIRECTORY", document.ManagedOriginalsRoot},
		{"CARLINA_MANAGED_ORIGINAL_STORE_KEY", "managed-originals"},
		{"CARLINA_MANAGED_ORIGINAL_MAX_BYTES", "2147483648"},
		{"CARLINA_BROWSER_UPLOAD_MAX_BYTES", "536870912"},
		{"CARLINA_BROWSER_UPLOAD_SPOOL_DIRECTORY", filepath.Join(document.StagingRoot, "browser-uploads")},
		{"CARLINA_BROWSER_UPLOAD_CHUNK_THRESHOLD", "67108864"},
		{"CARLINA_BROWSER_UPLOAD_TIMEOUT", "30m"},
		{"CARLINA_BROWSER_UPLOAD_CONCURRENCY", "2"},
		{"CARLINA_DATABASE_URL", "postgresql://nc-gallery@/carlina_gallery?host=/var/run/postgresql&sslmode=disable"},
		{"CARLINA_DATABASE_MAX_CONNECTIONS", "10"},
		{"CARLINA_DATABASE_MIN_CONNECTIONS", "1"},
		{"CARLINA_DATABASE_CONNECT_TIMEOUT", "5s"},
		{"CARLINA_DATABASE_HEALTH_TIMEOUT", "2s"},
		{"CARLINA_CREDENTIAL_KEY_FILE", document.ActiveKeyFile},
		{"CARLINA_CREDENTIAL_KEY_ID", document.ActiveKeyID},
		{"CARLINA_CREDENTIAL_PREVIOUS_KEYS_FILE", document.PreviousKeyManifestFile},
		{"CARLINA_CREDENTIAL_AUTHORITY_TIMEOUT", "15s"},
		{config.MapProfileEnv, document.MapProfile},
		{"CARLINA_LOG_FORMAT", "json"},
		{"CARLINA_AUTH_COOKIE_SECURE", strconv.FormatBool(secureCookies)},
		{"CARLINA_AUTH_SESSION_IDLE_TIMEOUT", "1440h"},
		{"CARLINA_AUTH_SESSION_ABSOLUTE_TIMEOUT", "8760h"},
		{"CARLINA_AUTH_MAP_FILTER_TTL", "5m"},
		{"CARLINA_AUTH_PASSWORD_CONCURRENCY", "2"},
		{"CARLINA_AUTH_LOGIN_FAILURE_LIMIT", "5"},
		{"CARLINA_AUTH_LOGIN_LOCK_DURATION", "15m"},
		{"CARLINA_HTTP_READ_HEADER_TIMEOUT", "5s"},
		{"CARLINA_HTTP_READ_TIMEOUT", "30s"},
		{"CARLINA_HTTP_WRITE_TIMEOUT", "30s"},
		{"CARLINA_HTTP_IDLE_TIMEOUT", "2m"},
		{"CARLINA_SHUTDOWN_TIMEOUT", "15s"},
		{"CARLINA_EMBEDDING_MAX_IMAGE_BYTES", "67108864"},
		{"CARLINA_EMBEDDING_PROBE_INTERVAL", "15m"},
		{"CARLINA_SEMANTIC_SEARCH_PER_MINUTE", "20"},
		{"CARLINA_SEMANTIC_SEARCH_CONCURRENCY", "2"},
		{"CARLINA_SOURCE_ORIGINAL_TIMEOUT", "10m"},
		{"CARLINA_SOURCE_ORIGINAL_MAX_BYTES", "2147483648"},
		{"CARLINA_NEXTCLOUD_REQUEST_TIMEOUT", "15s"},
		{"CARLINA_NEXTCLOUD_ORIGINAL_TIMEOUT", "10m"},
		{"CARLINA_NEXTCLOUD_ORIGINAL_MAX_BYTES", "2147483648"},
		{"CARLINA_NEXTCLOUD_REMOTE_CONCURRENCY", "8"},
		{"CARLINA_NEXTCLOUD_CLEANUP_INTERVAL", "5m"},
		{"CARLINA_NEXTCLOUD_RECONCILE_INTERVAL", "15m"},
		{"CARLINA_NEXTCLOUD_SCHEDULER_INTERVAL", "30s"},
		{"CARLINA_NEXTCLOUD_SCHEDULE_BATCH", "20"},
	}
	if document.LocalAI {
		for index := range values {
			if values[index][0] == "CARLINA_EMBEDDING_PROBE_INTERVAL" {
				values[index][1] = "1m"
			}
		}
		values = append(values, [2]string{"CARLINA_MANAGED_CPU_KEY_FILE", setup.ManagedCPUKeyFile})
	}
	values = appendMapEnvironment(values, document)
	var rendered strings.Builder
	for _, value := range values {
		rendered.WriteString(value[0])
		rendered.WriteByte('=')
		rendered.WriteString(value[1])
		rendered.WriteByte('\n')
	}
	return []byte(rendered.String())
}

func appendMapEnvironment(values [][2]string, document setup.InstallationDocument) [][2]string {
	if document.MapProfile != "open-vector" || document.MapOpenVector == nil {
		return values
	}
	profile := document.MapOpenVector
	values = append(values,
		[2]string{config.MapStylePathEnv, profile.StylePath},
		[2]string{config.MapAttributionEnv, profile.Attribution},
		[2]string{config.MapCenterEnv, formatMapTuple(profile.Center[:])},
		[2]string{config.MapInitialZoomEnv, formatMapFloat(profile.InitialZoom)},
	)
	if profile.AttributionURL != "" {
		values = append(values, [2]string{config.MapAttributionURLEnv, profile.AttributionURL})
	}
	if profile.Bounds != nil {
		values = append(values, [2]string{config.MapBoundsEnv, formatMapTuple(profile.Bounds[:])})
	}
	if profile.MinZoom != nil {
		values = append(values, [2]string{config.MapMinZoomEnv, formatMapFloat(*profile.MinZoom)})
	}
	if profile.MaxZoom != nil {
		values = append(values, [2]string{config.MapMaxZoomEnv, formatMapFloat(*profile.MaxZoom)})
	}
	return values
}

func formatMapTuple(values []float64) string {
	parts := make([]string, len(values))
	for index, value := range values {
		parts[index] = formatMapFloat(value)
	}
	return strings.Join(parts, ",")
}

func formatMapFloat(value float64) string {
	return strconv.FormatFloat(value, 'g', -1, 64)
}

func renderUnits(document setup.InstallationDocument, mediaCommands MediaStackCommands) []Unit {
	current := document.CurrentReleaseLink
	environment := document.EnvironmentFile
	dataRoot := document.DataRoot
	units := []Unit{
		{Name: APIUnitName, Contents: []byte(renderAPIUnit(current, environment, dataRoot))},
		{Name: SourceWorkerUnitName, Contents: []byte(renderSourceWorkerUnit(current, environment, dataRoot))},
		{Name: MediaWorkerUnitName, Contents: []byte(renderMediaWorkerUnit(current, environment, dataRoot, document.MediaStackRoot, filepath.Dir(mediaCommands.VIPS)))},
		{Name: CredentialWorkerUnitName, Contents: []byte(renderCredentialWorkerUnit(current, environment))},
	}
	if document.LocalAI {
		units = append(units, Unit{Name: ModelUnitName, Contents: []byte(renderModelUnit())}, Unit{Name: EmbeddingWorkerUnitName, Contents: []byte(renderEmbeddingWorkerUnit(current, environment, dataRoot))})
	}
	return units
}

func renderAPIUnit(current, environment, dataRoot string) string {
	return fmt.Sprintf(`[Unit]
Description=Carlina Gallery
Documentation=https://github.com/lukaszliniewicz/carlina-gallery
Wants=network-online.target postgresql.service
After=network-online.target postgresql.service
RequiresMountsFor=%s

[Service]
Type=simple
User=nc-gallery
Group=nc-gallery
WorkingDirectory=%s
EnvironmentFile=%s
ExecStart=%s/galleryd
Restart=on-failure
RestartSec=3s
TimeoutStopSec=20s
UMask=0027

%s
ReadOnlyPaths=%s
ReadWritePaths=%s

[Install]
WantedBy=multi-user.target
`, dataRoot, current, environment, current, hardening("AF_UNIX AF_INET AF_INET6"), current, dataRoot)
}

func renderSourceWorkerUnit(current, environment, dataRoot string) string {
	return fmt.Sprintf(`[Unit]
Description=Carlina Gallery Nextcloud source worker
Documentation=https://github.com/lukaszliniewicz/carlina-gallery
Wants=network-online.target postgresql.service
After=network-online.target postgresql.service
RequiresMountsFor=%s

[Service]
Type=simple
User=nc-gallery
Group=nc-gallery
WorkingDirectory=%s
EnvironmentFile=%s
ExecStart=%s/galleryd worker source --watch --max-jobs=4 --poll-interval=2s --job-timeout=15m --worker-id=%%H-source-1
Restart=on-failure
RestartSec=3s
TimeoutStopSec=20s
UMask=0027

%s
ReadOnlyPaths=%s
ReadWritePaths=%s

[Install]
WantedBy=multi-user.target
`, dataRoot, current, environment, current, hardening("AF_UNIX AF_INET AF_INET6"), current, dataRoot)
}

func renderMediaWorkerUnit(current, environment, dataRoot, mediaStackRoot, mediaPrefix string) string {
	return fmt.Sprintf(`[Unit]
Description=Carlina Gallery media inspection worker
Documentation=https://github.com/lukaszliniewicz/carlina-gallery
Wants=postgresql.service
After=postgresql.service
RequiresMountsFor=%s

[Service]
Type=simple
User=nc-gallery
Group=nc-gallery
WorkingDirectory=%s
EnvironmentFile=%s
ExecStart=%s/galleryd worker media --watch --max-jobs=64 --poll-interval=2s --job-timeout=15m --worker-id=%%H-media-1 --vips-command %s/carlina-vips --vipsheader-command %s/carlina-vipsheader --libraw-capabilities-command %s/carlina-libraw-capabilities
Restart=on-failure
RestartSec=3s
TimeoutStopSec=20s
UMask=0027
MemoryHigh=5G
MemoryMax=6G
MemorySwapMax=1G
CPUQuota=400%%
TasksMax=256

%s
ReadOnlyPaths=%s %s
ReadWritePaths=%s

[Install]
WantedBy=multi-user.target
`, dataRoot, current, environment, current, mediaPrefix, mediaPrefix, mediaPrefix, hardening("AF_UNIX"), current, mediaStackRoot, dataRoot)
}

func renderCredentialWorkerUnit(current, environment string) string {
	return fmt.Sprintf(`[Unit]
Description=Carlina Gallery credential-key rewrap worker
Documentation=https://github.com/lukaszliniewicz/carlina-gallery
Wants=postgresql.service
After=postgresql.service

[Service]
Type=simple
User=nc-gallery
Group=nc-gallery
WorkingDirectory=%s
EnvironmentFile=%s
ExecStart=%s/galleryd worker credential --watch --max-jobs=1 --poll-interval=2s --job-timeout=15m --batch-size=100 --worker-id=%%H-credential-1
Restart=on-failure
RestartSec=3s
TimeoutStopSec=20s
UMask=0077

%s
ReadOnlyPaths=%s /etc/carlina-gallery

[Install]
WantedBy=multi-user.target
`, current, environment, current, hardening("AF_UNIX AF_INET AF_INET6"), current)
}

func hardening(addressFamilies string) string {
	return `NoNewPrivileges=yes
PrivateDevices=yes
PrivateTmp=yes
ProtectClock=yes
ProtectControlGroups=yes
ProtectHome=yes
ProtectHostname=yes
ProtectKernelLogs=yes
ProtectKernelModules=yes
ProtectKernelTunables=yes
ProtectProc=invisible
ProtectSystem=strict
ProcSubset=pid
RemoveIPC=yes
RestrictAddressFamilies=` + addressFamilies + `
RestrictNamespaces=yes
RestrictRealtime=yes
RestrictSUIDSGID=yes
LockPersonality=yes
MemoryDenyWriteExecute=yes
CapabilityBoundingSet=
AmbientCapabilities=
SystemCallArchitectures=native`
}

func renderEmbeddingWorkerUnit(current, environment, dataRoot string) string {
	return fmt.Sprintf(`[Unit]
Description=Carlina Gallery semantic embedding worker
Wants=postgresql.service
After=postgresql.service
RequiresMountsFor=%s

[Service]
Type=simple
User=nc-gallery
Group=nc-gallery
WorkingDirectory=%s
EnvironmentFile=%s
ExecStart=%s/galleryd worker embedding --watch --max-jobs=1 --poll-interval=2s --job-timeout=5m --worker-id=%%H-embedding-1
Restart=on-failure
RestartSec=3s
TimeoutStopSec=20s
UMask=0027

%s
ReadOnlyPaths=%s %s

[Install]
WantedBy=multi-user.target
`, dataRoot, current, environment, current, hardening("AF_UNIX AF_INET AF_INET6"), current, dataRoot)
}

func renderModelUnit() string {
	return fmt.Sprintf(`[Unit]
Description=Carlina Gallery managed CPU embedding service
After=local-fs.target

[Service]
Type=simple
DynamicUser=yes
User=carlina-openclip
WorkingDirectory=%s
Environment=HF_HUB_OFFLINE=1
Environment=HF_HOME=%s/models
Environment=TOKENIZERS_PARALLELISM=false
Environment=TRANSFORMERS_OFFLINE=1
Environment=PYTHONDONTWRITEBYTECODE=1
LoadCredential=openclip-api.key:%s
ExecStart=%s/venv/bin/python %s/service/carlina_openclip/server.py --host=127.0.0.1 --port=18096 --model=ViT-B-16-SigLIP2 --model-id=timm/ViT-B-16-SigLIP2 --preprocess-tag=webli --checkpoint=%s/models/ViT-B-16-SigLIP2.safetensors --expected-sha256=d0a51069d2fa6c95b371b3bffd2a2c765c1815004798ee99f075290dbca73041 --model-config-dir=%s/models/ViT-B-16-SigLIP2 --expected-model-config-sha256=89d451d832e11347ce68702b6711e838732d4f4e34621bcbf7f18ab5b0c08a56 --api-key-file=%%d/openclip-api.key --threads=4 --max-batch=4 --max-image-bytes=16777216 --max-total-image-bytes=33554432 --max-request-bytes=50331648 --max-pixels=25000000 --max-concurrent-requests=2
Restart=on-failure
RestartSec=5s
TimeoutStartSec=3m
TimeoutStopSec=20s
UMask=0027
MemoryHigh=3800M
MemoryMax=4G
MemorySwapMax=0
TasksMax=64

%s
InaccessiblePaths=/etc/carlina-gallery
ReadOnlyPaths=%s
IPAddressDeny=any
IPAddressAllow=localhost

[Install]
WantedBy=multi-user.target
`, setup.ManagedCPURoot, setup.ManagedCPURoot, setup.ManagedCPUKeyFile, setup.ManagedCPURoot, setup.ManagedCPURoot, setup.ManagedCPURoot, setup.ManagedCPURoot, strings.ReplaceAll(hardening("AF_INET"), "MemoryDenyWriteExecute=yes\n", ""), setup.ManagedCPURoot)
}
