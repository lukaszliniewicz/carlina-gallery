// Package config loads and validates Carlina Gallery process configuration.
package config

import (
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const ProductName = "Carlina Gallery"

const (
	DefaultDerivativeRAMCacheBytes                 int64 = 256 << 20
	DefaultDerivativeRAMCacheMaxEntryBytes         int64 = 32 << 20
	MaxDerivativeRAMCacheBytes                     int64 = 4 << 30
	MaxDerivativeRAMCacheEntryBytes                int64 = 2 << 30
	DefaultDerivativeRAMCacheWarmRecentWindow            = 30 * 24 * time.Hour
	DefaultDerivativeRAMCacheWarmReconcileInterval       = 5 * time.Minute
)

var storeKeyPattern = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,99}$`)

// Config is the process-level configuration used by galleryd. Secret-bearing
// provider configuration will live behind secret references in a later phase.
type Config struct {
	Environment                             string
	ListenAddress                           string
	PublicURL                               string
	WebDirectory                            string
	DerivativeDirectory                     string
	DerivativeStoreKey                      string
	DerivativeMaxBytes                      int64
	DerivativeRAMCacheBytes                 int64
	DerivativeRAMCacheMaxEntryBytes         int64
	DerivativeRAMCacheWarming               bool
	DerivativeRAMCacheWarmRecentWindow      time.Duration
	DerivativeRAMCacheWarmReconcileInterval time.Duration
	ManagedOriginalDirectory                string
	ManagedOriginalStoreKey                 string
	ManagedOriginalMaxBytes                 int64
	BrowserUploadMaxBytes                   int64
	BrowserUploadSpoolDirectory             string
	BrowserUploadChunkThreshold             int64
	BrowserUploadTimeout                    time.Duration
	BrowserUploadConcurrency                int32
	EmbeddingMaxImageBytes                  int64
	EmbeddingProbeInterval                  time.Duration
	SemanticSearchPerMinute                 int32
	SemanticSearchConcurrency               int32
	DatabaseURL                             string
	DatabaseMaxConns                        int32
	DatabaseMinConns                        int32
	NextcloudURL                            string
	NextcloudRequestTimeout                 time.Duration
	NextcloudOriginalTimeout                time.Duration
	NextcloudOriginalMaxBytes               int64
	// SourceOriginal* are provider-neutral delivery limits. The older
	// Nextcloud names remain accepted for operator compatibility.
	SourceOriginalTimeout  time.Duration
	SourceOriginalMaxBytes int64
	SourceInputBudgetBytes int64
	SourceInputObjectLimit int32
	SourceInputIdleSeconds int32
	LocalSourceRootsFile   string
	// PhotoDirectory holds the folders that administrators may add as sources,
	// one mount each. LocalSourceRootsFile lists them explicitly instead.
	PhotoDirectory             string
	NextcloudConcurrency       int32
	NextcloudCleanupInterval   time.Duration
	NextcloudReconcileInterval time.Duration
	NextcloudSchedulerInterval time.Duration
	NextcloudScheduleBatch     int32
	CredentialKeyFile          string
	CredentialKeyID            string
	CredentialPreviousKeysFile string
	// ManagedCPUKeyFile is an operator-owned reference, never a browser input.
	// An empty value leaves independently managed providers available as before.
	ManagedCPUKeyFile string
	// CredentialAuthorityTimeout bounds the startup-only installation-lock
	// synchronization. It deliberately does not govern rotation or rewrap work.
	CredentialAuthorityTimeout time.Duration
	AuthCookieSecure           bool
	AuthSessionIdle            time.Duration
	AuthSessionAbsolute        time.Duration
	AuthMapFilterTTL           time.Duration
	AuthPasswordConcurrency    int32
	AuthLoginFailureLimit      int32
	AuthLoginLockDuration      time.Duration
	DatabaseConnect            time.Duration
	DatabaseHealth             time.Duration
	LogFormat                  string
	ObservabilityAddress       string
	ObservabilityProfiling     bool
	ReadHeaderTimeout          time.Duration
	ReadTimeout                time.Duration
	WriteTimeout               time.Duration
	IdleTimeout                time.Duration
	ShutdownTimeout            time.Duration
}

// LookupEnv matches os.LookupEnv and makes configuration loading deterministic
// in tests.
type LookupEnv func(string) (string, bool)

// Load reads configuration from the current process environment.
func Load() (Config, error) {
	return LoadWithLookup(lookupProcessEnvironment)
}

// LoadWithLookup reads, normalizes, and validates configuration using lookup.
func LoadWithLookup(lookup LookupEnv) (Config, error) {
	cfg := Config{
		Environment:                 readString(lookup, "CARLINA_ENVIRONMENT", "development"),
		ListenAddress:               readString(lookup, "CARLINA_HTTP_ADDRESS", "127.0.0.1:8088"),
		PublicURL:                   strings.TrimSuffix(readString(lookup, "CARLINA_PUBLIC_URL", ""), "/"),
		WebDirectory:                filepath.Clean(readString(lookup, "CARLINA_WEB_DIRECTORY", "web/build")),
		DerivativeDirectory:         filepath.Clean(readString(lookup, "CARLINA_DERIVATIVE_DIRECTORY", "var/derivatives")),
		DerivativeStoreKey:          readString(lookup, "CARLINA_DERIVATIVE_STORE_KEY", "local-derivatives"),
		ManagedOriginalDirectory:    cleanOptionalPath(readString(lookup, "CARLINA_MANAGED_ORIGINAL_DIRECTORY", "")),
		BrowserUploadSpoolDirectory: filepath.Clean(readString(lookup, "CARLINA_BROWSER_UPLOAD_SPOOL_DIRECTORY", "var/upload-spool")),
		ManagedOriginalStoreKey:     readString(lookup, "CARLINA_MANAGED_ORIGINAL_STORE_KEY", "local-originals"),
		DatabaseURL:                 readString(lookup, "CARLINA_DATABASE_URL", ""),
		NextcloudURL:                strings.TrimSuffix(readString(lookup, "CARLINA_NEXTCLOUD_URL", ""), "/"),
		LocalSourceRootsFile:        cleanOptionalPath(readString(lookup, "CARLINA_LOCAL_SOURCE_ROOTS_FILE", "")),
		PhotoDirectory:              cleanOptionalPath(readString(lookup, "CARLINA_PHOTO_DIRECTORY", "")),
		CredentialKeyFile:           cleanOptionalPath(readString(lookup, "CARLINA_CREDENTIAL_KEY_FILE", "")),
		CredentialKeyID:             readString(lookup, "CARLINA_CREDENTIAL_KEY_ID", "primary"),
		CredentialPreviousKeysFile:  cleanOptionalPath(readString(lookup, "CARLINA_CREDENTIAL_PREVIOUS_KEYS_FILE", "")),
		ManagedCPUKeyFile:           cleanOptionalPath(readString(lookup, "CARLINA_MANAGED_CPU_KEY_FILE", "")),
		LogFormat:                   readString(lookup, "CARLINA_LOG_FORMAT", "text"),
		ObservabilityAddress:        readString(lookup, "CARLINA_OBSERVABILITY_ADDRESS", ""),
	}

	var err error
	if cfg.ObservabilityProfiling, err = readBool(lookup, "CARLINA_OBSERVABILITY_PROFILING", false); err != nil {
		return Config{}, err
	}
	if cfg.DatabaseMaxConns, err = readInt32(lookup, "CARLINA_DATABASE_MAX_CONNECTIONS", 10); err != nil {
		return Config{}, err
	}
	if cfg.DatabaseMinConns, err = readInt32(lookup, "CARLINA_DATABASE_MIN_CONNECTIONS", 1); err != nil {
		return Config{}, err
	}
	if cfg.ManagedOriginalMaxBytes, err = readInt64(lookup, "CARLINA_MANAGED_ORIGINAL_MAX_BYTES", 2<<30); err != nil {
		return Config{}, err
	}
	if cfg.DerivativeMaxBytes, err = readInt64(lookup, "CARLINA_DERIVATIVE_MAX_BYTES", 512<<20); err != nil {
		return Config{}, err
	}
	if cfg.DerivativeRAMCacheBytes, err = readInt64(lookup, "CARLINA_DERIVATIVE_RAM_CACHE_BYTES", DefaultDerivativeRAMCacheBytes); err != nil {
		return Config{}, err
	}
	if cfg.DerivativeRAMCacheMaxEntryBytes, err = readInt64(lookup, "CARLINA_DERIVATIVE_RAM_CACHE_MAX_ENTRY_BYTES", DefaultDerivativeRAMCacheMaxEntryBytes); err != nil {
		return Config{}, err
	}
	if cfg.DerivativeRAMCacheWarming, err = readBool(lookup, "CARLINA_DERIVATIVE_RAM_CACHE_WARMING", true); err != nil {
		return Config{}, err
	}
	if cfg.DerivativeRAMCacheWarmRecentWindow, err = readDuration(lookup, "CARLINA_DERIVATIVE_RAM_CACHE_WARM_RECENT_WINDOW", DefaultDerivativeRAMCacheWarmRecentWindow); err != nil {
		return Config{}, err
	}
	if cfg.DerivativeRAMCacheWarmReconcileInterval, err = readDuration(lookup, "CARLINA_DERIVATIVE_RAM_CACHE_WARM_RECONCILE_INTERVAL", DefaultDerivativeRAMCacheWarmReconcileInterval); err != nil {
		return Config{}, err
	}
	if cfg.EmbeddingMaxImageBytes, err = readInt64(lookup, "CARLINA_EMBEDDING_MAX_IMAGE_BYTES", 64<<20); err != nil {
		return Config{}, err
	}
	if cfg.EmbeddingProbeInterval, err = readDuration(lookup, "CARLINA_EMBEDDING_PROBE_INTERVAL", 15*time.Minute); err != nil {
		return Config{}, err
	}
	if cfg.SemanticSearchPerMinute, err = readInt32(lookup, "CARLINA_SEMANTIC_SEARCH_PER_MINUTE", 20); err != nil {
		return Config{}, err
	}
	if cfg.SemanticSearchConcurrency, err = readInt32(lookup, "CARLINA_SEMANTIC_SEARCH_CONCURRENCY", 2); err != nil {
		return Config{}, err
	}
	if cfg.NextcloudOriginalMaxBytes, err = readInt64(lookup, "CARLINA_NEXTCLOUD_ORIGINAL_MAX_BYTES", 2<<30); err != nil {
		return Config{}, err
	}
	if cfg.SourceOriginalMaxBytes, err = readInt64(lookup, "CARLINA_SOURCE_ORIGINAL_MAX_BYTES", cfg.NextcloudOriginalMaxBytes); err != nil {
		return Config{}, err
	}
	if cfg.SourceInputBudgetBytes, err = readInt64(lookup, "CARLINA_SOURCE_INPUT_BUDGET_BYTES", max(int64(4<<30), cfg.SourceOriginalMaxBytes)); err != nil {
		return Config{}, err
	}
	if cfg.SourceInputObjectLimit, err = readInt32(lookup, "CARLINA_SOURCE_INPUT_OBJECT_LIMIT", 16); err != nil {
		return Config{}, err
	}
	if cfg.SourceInputIdleSeconds, err = readInt32(lookup, "CARLINA_SOURCE_INPUT_IDLE_SECONDS", 30); err != nil {
		return Config{}, err
	}
	browserUploadDefault := min(int64(512<<20), cfg.ManagedOriginalMaxBytes, cfg.SourceOriginalMaxBytes)
	if cfg.BrowserUploadMaxBytes, err = readInt64(lookup, "CARLINA_BROWSER_UPLOAD_MAX_BYTES", browserUploadDefault); err != nil {
		return Config{}, err
	}
	if cfg.BrowserUploadChunkThreshold, err = readInt64(lookup, "CARLINA_BROWSER_UPLOAD_CHUNK_THRESHOLD", 64<<20); err != nil {
		return Config{}, err
	}
	if cfg.AuthLoginFailureLimit, err = readInt32(lookup, "CARLINA_AUTH_LOGIN_FAILURE_LIMIT", 5); err != nil {
		return Config{}, err
	}
	if cfg.AuthPasswordConcurrency, err = readInt32(lookup, "CARLINA_AUTH_PASSWORD_CONCURRENCY", 2); err != nil {
		return Config{}, err
	}
	if cfg.NextcloudConcurrency, err = readInt32(lookup, "CARLINA_NEXTCLOUD_REMOTE_CONCURRENCY", 8); err != nil {
		return Config{}, err
	}
	if cfg.BrowserUploadConcurrency, err = readInt32(lookup, "CARLINA_BROWSER_UPLOAD_CONCURRENCY", 2); err != nil {
		return Config{}, err
	}
	if cfg.NextcloudScheduleBatch, err = readInt32(lookup, "CARLINA_NEXTCLOUD_SCHEDULE_BATCH", 20); err != nil {
		return Config{}, err
	}
	// Browsers keep secure cookies only for https, and many home networks have none.
	secureDefault := strings.HasPrefix(strings.ToLower(cfg.PublicURL), "https://")
	if cfg.AuthCookieSecure, err = readBool(lookup, "CARLINA_AUTH_COOKIE_SECURE", secureDefault); err != nil {
		return Config{}, err
	}
	if cfg.AuthSessionIdle, err = readDuration(lookup, "CARLINA_AUTH_SESSION_IDLE_TIMEOUT", 60*24*time.Hour); err != nil {
		return Config{}, err
	}
	if cfg.AuthSessionAbsolute, err = readDuration(lookup, "CARLINA_AUTH_SESSION_ABSOLUTE_TIMEOUT", 365*24*time.Hour); err != nil {
		return Config{}, err
	}
	if cfg.AuthMapFilterTTL, err = readDuration(lookup, "CARLINA_AUTH_MAP_FILTER_TTL", 5*time.Minute); err != nil {
		return Config{}, err
	}
	if cfg.AuthLoginLockDuration, err = readDuration(lookup, "CARLINA_AUTH_LOGIN_LOCK_DURATION", 15*time.Minute); err != nil {
		return Config{}, err
	}
	if cfg.NextcloudRequestTimeout, err = readDuration(lookup, "CARLINA_NEXTCLOUD_REQUEST_TIMEOUT", 15*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.NextcloudOriginalTimeout, err = readDuration(lookup, "CARLINA_NEXTCLOUD_ORIGINAL_TIMEOUT", 10*time.Minute); err != nil {
		return Config{}, err
	}
	if cfg.SourceOriginalTimeout, err = readDuration(lookup, "CARLINA_SOURCE_ORIGINAL_TIMEOUT", cfg.NextcloudOriginalTimeout); err != nil {
		return Config{}, err
	}
	if cfg.BrowserUploadTimeout, err = readDuration(lookup, "CARLINA_BROWSER_UPLOAD_TIMEOUT", 30*time.Minute); err != nil {
		return Config{}, err
	}
	if cfg.NextcloudCleanupInterval, err = readDuration(lookup, "CARLINA_NEXTCLOUD_CLEANUP_INTERVAL", 5*time.Minute); err != nil {
		return Config{}, err
	}
	if cfg.NextcloudReconcileInterval, err = readDuration(lookup, "CARLINA_NEXTCLOUD_RECONCILE_INTERVAL", 15*time.Minute); err != nil {
		return Config{}, err
	}
	if cfg.NextcloudSchedulerInterval, err = readDuration(lookup, "CARLINA_NEXTCLOUD_SCHEDULER_INTERVAL", 30*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.DatabaseConnect, err = readDuration(lookup, "CARLINA_DATABASE_CONNECT_TIMEOUT", 5*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.DatabaseHealth, err = readDuration(lookup, "CARLINA_DATABASE_HEALTH_TIMEOUT", 2*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.CredentialAuthorityTimeout, err = readDuration(lookup, "CARLINA_CREDENTIAL_AUTHORITY_TIMEOUT", 15*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.ReadHeaderTimeout, err = readDuration(lookup, "CARLINA_HTTP_READ_HEADER_TIMEOUT", 5*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.ReadTimeout, err = readDuration(lookup, "CARLINA_HTTP_READ_TIMEOUT", 30*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.WriteTimeout, err = readDuration(lookup, "CARLINA_HTTP_WRITE_TIMEOUT", 30*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.IdleTimeout, err = readDuration(lookup, "CARLINA_HTTP_IDLE_TIMEOUT", 2*time.Minute); err != nil {
		return Config{}, err
	}
	if cfg.ShutdownTimeout, err = readDuration(lookup, "CARLINA_SHUTDOWN_TIMEOUT", 15*time.Second); err != nil {
		return Config{}, err
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate rejects ambiguous or unsafe process configuration before startup.
func (cfg Config) Validate() error {
	validEnvironments := map[string]bool{
		"development": true,
		"test":        true,
		"staging":     true,
		"production":  true,
	}
	if !validEnvironments[cfg.Environment] {
		return fmt.Errorf("CARLINA_ENVIRONMENT must be development, test, staging, or production")
	}

	_, portText, err := net.SplitHostPort(cfg.ListenAddress)
	if err != nil {
		return fmt.Errorf("CARLINA_HTTP_ADDRESS must be a host:port pair: %w", err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("CARLINA_HTTP_ADDRESS port must be between 1 and 65535")
	}

	if cfg.WebDirectory == "" || cfg.WebDirectory == "." {
		return fmt.Errorf("CARLINA_WEB_DIRECTORY must name a directory")
	}
	if cfg.DerivativeDirectory == "" || cfg.DerivativeDirectory == "." {
		return fmt.Errorf("CARLINA_DERIVATIVE_DIRECTORY must name a directory")
	}
	if cfg.ManagedOriginalDirectory == "." {
		return fmt.Errorf("CARLINA_MANAGED_ORIGINAL_DIRECTORY must name a directory when configured")
	}
	if cfg.BrowserUploadSpoolDirectory == "" || cfg.BrowserUploadSpoolDirectory == "." {
		return fmt.Errorf("CARLINA_BROWSER_UPLOAD_SPOOL_DIRECTORY must name a directory")
	}
	if cfg.LocalSourceRootsFile == "." {
		return fmt.Errorf("CARLINA_LOCAL_SOURCE_ROOTS_FILE must name a file when configured")
	}
	if !storeKeyPattern.MatchString(cfg.ManagedOriginalStoreKey) {
		return fmt.Errorf("CARLINA_MANAGED_ORIGINAL_STORE_KEY must match %s", storeKeyPattern.String())
	}
	if !storeKeyPattern.MatchString(cfg.DerivativeStoreKey) {
		return fmt.Errorf("CARLINA_DERIVATIVE_STORE_KEY must match %s", storeKeyPattern.String())
	}
	if cfg.ManagedOriginalStoreKey == cfg.DerivativeStoreKey {
		return fmt.Errorf("managed-original and derivative store keys must be distinct")
	}
	if cfg.ManagedOriginalMaxBytes < 1 || cfg.ManagedOriginalMaxBytes > 1<<40 {
		return fmt.Errorf("CARLINA_MANAGED_ORIGINAL_MAX_BYTES must be between 1 and %d", int64(1<<40))
	}
	if cfg.DerivativeMaxBytes < 1 || cfg.DerivativeMaxBytes > 2<<30 {
		return fmt.Errorf("CARLINA_DERIVATIVE_MAX_BYTES must be between 1 and %d", int64(2<<30))
	}
	if cfg.DerivativeRAMCacheBytes < 0 || cfg.DerivativeRAMCacheBytes > MaxDerivativeRAMCacheBytes {
		return fmt.Errorf("CARLINA_DERIVATIVE_RAM_CACHE_BYTES must be between 0 and %d", MaxDerivativeRAMCacheBytes)
	}
	if cfg.DerivativeRAMCacheMaxEntryBytes < 1 || cfg.DerivativeRAMCacheMaxEntryBytes > MaxDerivativeRAMCacheEntryBytes {
		return fmt.Errorf("CARLINA_DERIVATIVE_RAM_CACHE_MAX_ENTRY_BYTES must be between 1 and %d", MaxDerivativeRAMCacheEntryBytes)
	}
	if cfg.DerivativeRAMCacheBytes > 0 && cfg.DerivativeRAMCacheMaxEntryBytes > cfg.DerivativeRAMCacheBytes {
		return fmt.Errorf("CARLINA_DERIVATIVE_RAM_CACHE_MAX_ENTRY_BYTES must not exceed CARLINA_DERIVATIVE_RAM_CACHE_BYTES when the cache is enabled")
	}
	if cfg.DerivativeRAMCacheWarmRecentWindow < time.Hour || cfg.DerivativeRAMCacheWarmRecentWindow > 365*24*time.Hour {
		return fmt.Errorf("CARLINA_DERIVATIVE_RAM_CACHE_WARM_RECENT_WINDOW must be between 1h and 365d")
	}
	if cfg.DerivativeRAMCacheWarmReconcileInterval < 30*time.Second || cfg.DerivativeRAMCacheWarmReconcileInterval > 24*time.Hour {
		return fmt.Errorf("CARLINA_DERIVATIVE_RAM_CACHE_WARM_RECONCILE_INTERVAL must be between 30s and 24h")
	}
	if cfg.EmbeddingMaxImageBytes < 64<<10 || cfg.EmbeddingMaxImageBytes > 64<<20 {
		return fmt.Errorf("CARLINA_EMBEDDING_MAX_IMAGE_BYTES must be between %d and %d", int64(64<<10), int64(64<<20))
	}
	if cfg.EmbeddingProbeInterval < time.Minute || cfg.EmbeddingProbeInterval > 24*time.Hour {
		return fmt.Errorf("CARLINA_EMBEDDING_PROBE_INTERVAL must be between 1m and 24h")
	}
	if cfg.SemanticSearchPerMinute < 1 || cfg.SemanticSearchPerMinute > 600 {
		return fmt.Errorf("CARLINA_SEMANTIC_SEARCH_PER_MINUTE must be between 1 and 600")
	}
	if cfg.SemanticSearchConcurrency < 1 || cfg.SemanticSearchConcurrency > 32 {
		return fmt.Errorf("CARLINA_SEMANTIC_SEARCH_CONCURRENCY must be between 1 and 32")
	}
	if cfg.NextcloudOriginalMaxBytes < 1 || cfg.NextcloudOriginalMaxBytes > 1<<40 {
		return fmt.Errorf("CARLINA_NEXTCLOUD_ORIGINAL_MAX_BYTES must be between 1 and %d", int64(1<<40))
	}
	if cfg.SourceOriginalMaxBytes < 1 || cfg.SourceOriginalMaxBytes > 1<<40 {
		return fmt.Errorf("CARLINA_SOURCE_ORIGINAL_MAX_BYTES must be between 1 and %d", int64(1<<40))
	}
	if cfg.SourceInputBudgetBytes < cfg.SourceOriginalMaxBytes || cfg.SourceInputBudgetBytes > 1<<40 {
		return fmt.Errorf("CARLINA_SOURCE_INPUT_BUDGET_BYTES must cover the per-original limit and be no greater than 1 TiB")
	}
	if cfg.SourceInputObjectLimit < 1 || cfg.SourceInputObjectLimit > 256 ||
		cfg.SourceInputIdleSeconds < 1 || cfg.SourceInputIdleSeconds > 600 {
		return fmt.Errorf("temporary source input object limit must be 1..256 and idle seconds 1..600")
	}
	if cfg.BrowserUploadMaxBytes < 1 || cfg.BrowserUploadMaxBytes > cfg.ManagedOriginalMaxBytes ||
		cfg.BrowserUploadMaxBytes > cfg.SourceOriginalMaxBytes {
		return fmt.Errorf("CARLINA_BROWSER_UPLOAD_MAX_BYTES must be positive and no greater than the managed and source original limits")
	}
	if cfg.BrowserUploadChunkThreshold < 5<<20 || cfg.BrowserUploadChunkThreshold > 1<<40 {
		return fmt.Errorf("CARLINA_BROWSER_UPLOAD_CHUNK_THRESHOLD must be between 5 MiB and 1 TiB")
	}
	if (cfg.Environment == "staging" || cfg.Environment == "production") && cfg.DatabaseURL == "" {
		return fmt.Errorf("CARLINA_DATABASE_URL is required in staging and production")
	}
	if err := validatePublicURL(cfg.PublicURL); err != nil {
		return err
	}
	if err := validateServiceURL("CARLINA_NEXTCLOUD_URL", cfg.NextcloudURL, cfg.Environment); err != nil {
		return err
	}
	if cfg.NextcloudURL != "" && cfg.DatabaseURL == "" {
		return fmt.Errorf("CARLINA_DATABASE_URL is required when CARLINA_NEXTCLOUD_URL is configured")
	}
	if cfg.PhotoDirectory != "" && (!filepath.IsAbs(cfg.PhotoDirectory) || cfg.LocalSourceRootsFile != "") {
		return fmt.Errorf("CARLINA_PHOTO_DIRECTORY must be an absolute path and cannot be combined with CARLINA_LOCAL_SOURCE_ROOTS_FILE")
	}
	if cfg.LocalSourceRootsFile != "" && cfg.DatabaseURL == "" {
		return fmt.Errorf("CARLINA_DATABASE_URL is required when CARLINA_LOCAL_SOURCE_ROOTS_FILE is configured")
	}
	if cfg.NextcloudURL != "" && cfg.CredentialKeyFile == "" {
		return fmt.Errorf("CARLINA_CREDENTIAL_KEY_FILE is required when CARLINA_NEXTCLOUD_URL is configured")
	}
	if cfg.CredentialKeyFile != "" && !storeKeyPattern.MatchString(cfg.CredentialKeyID) {
		return fmt.Errorf("CARLINA_CREDENTIAL_KEY_ID must match %s", storeKeyPattern.String())
	}
	if cfg.CredentialPreviousKeysFile == "." {
		return fmt.Errorf("CARLINA_CREDENTIAL_PREVIOUS_KEYS_FILE must name a file when configured")
	}
	if cfg.CredentialPreviousKeysFile != "" && cfg.CredentialKeyFile == "" {
		return fmt.Errorf("CARLINA_CREDENTIAL_PREVIOUS_KEYS_FILE requires CARLINA_CREDENTIAL_KEY_FILE")
	}
	if cfg.Environment == "production" {
		for _, reference := range []struct {
			name  string
			value string
		}{
			{name: "CARLINA_CREDENTIAL_KEY_FILE", value: cfg.CredentialKeyFile},
			{name: "CARLINA_CREDENTIAL_PREVIOUS_KEYS_FILE", value: cfg.CredentialPreviousKeysFile},
			{name: "CARLINA_BROWSER_UPLOAD_SPOOL_DIRECTORY", value: cfg.BrowserUploadSpoolDirectory},
		} {
			if reference.value != "" && !filepath.IsAbs(reference.value) {
				return fmt.Errorf("%s must be an absolute path in production", reference.name)
			}
		}
	}
	if cfg.AuthSessionIdle < time.Minute || cfg.AuthSessionIdle > 365*24*time.Hour {
		return fmt.Errorf("CARLINA_AUTH_SESSION_IDLE_TIMEOUT must be between 1m and 8760h")
	}
	if cfg.AuthSessionAbsolute < cfg.AuthSessionIdle || cfg.AuthSessionAbsolute > 365*24*time.Hour {
		return fmt.Errorf("CARLINA_AUTH_SESSION_ABSOLUTE_TIMEOUT must be at least the idle timeout and no more than 8760h")
	}
	if cfg.AuthMapFilterTTL < 30*time.Second || cfg.AuthMapFilterTTL > time.Hour {
		return fmt.Errorf("CARLINA_AUTH_MAP_FILTER_TTL must be between 30s and 1h")
	}
	if cfg.AuthLoginFailureLimit < 2 || cfg.AuthLoginFailureLimit > 100 {
		return fmt.Errorf("CARLINA_AUTH_LOGIN_FAILURE_LIMIT must be between 2 and 100")
	}
	if cfg.AuthPasswordConcurrency < 1 || cfg.AuthPasswordConcurrency > 16 {
		return fmt.Errorf("CARLINA_AUTH_PASSWORD_CONCURRENCY must be between 1 and 16")
	}
	if cfg.NextcloudConcurrency < 1 || cfg.NextcloudConcurrency > 64 {
		return fmt.Errorf("CARLINA_NEXTCLOUD_REMOTE_CONCURRENCY must be between 1 and 64")
	}
	if cfg.BrowserUploadConcurrency < 1 || cfg.BrowserUploadConcurrency > 16 {
		return fmt.Errorf("CARLINA_BROWSER_UPLOAD_CONCURRENCY must be between 1 and 16")
	}
	if cfg.NextcloudScheduleBatch < 1 || cfg.NextcloudScheduleBatch > 1000 {
		return fmt.Errorf("CARLINA_NEXTCLOUD_SCHEDULE_BATCH must be between 1 and 1000")
	}
	if cfg.AuthLoginLockDuration < time.Minute || cfg.AuthLoginLockDuration > 24*time.Hour {
		return fmt.Errorf("CARLINA_AUTH_LOGIN_LOCK_DURATION must be between 1m and 24h")
	}
	if cfg.AuthCookieSecure && cfg.PublicURL != "" && strings.HasPrefix(cfg.PublicURL, "http://") {
		return fmt.Errorf("CARLINA_AUTH_COOKIE_SECURE requires an https CARLINA_PUBLIC_URL")
	}
	if cfg.DatabaseMaxConns < 1 || cfg.DatabaseMaxConns > 100 {
		return fmt.Errorf("CARLINA_DATABASE_MAX_CONNECTIONS must be between 1 and 100")
	}
	if cfg.DatabaseMinConns < 0 || cfg.DatabaseMinConns > cfg.DatabaseMaxConns {
		return fmt.Errorf("CARLINA_DATABASE_MIN_CONNECTIONS must be between 0 and CARLINA_DATABASE_MAX_CONNECTIONS")
	}
	if cfg.LogFormat != "text" && cfg.LogFormat != "json" {
		return fmt.Errorf("CARLINA_LOG_FORMAT must be text or json")
	}
	if cfg.ObservabilityAddress != "" {
		host, portText, err := net.SplitHostPort(cfg.ObservabilityAddress)
		ip := net.ParseIP(host)
		port, portErr := strconv.Atoi(portText)
		if err != nil || ip == nil || (!ip.IsLoopback() && !ip.IsUnspecified()) || portErr != nil || port < 1024 || port > 65535 {
			return fmt.Errorf("CARLINA_OBSERVABILITY_ADDRESS requires a loopback or wildcard IP and port between 1024 and 65535")
		}
	}
	if cfg.ObservabilityProfiling && cfg.ObservabilityAddress == "" {
		return fmt.Errorf("CARLINA_OBSERVABILITY_PROFILING requires CARLINA_OBSERVABILITY_ADDRESS")
	}

	timeouts := map[string]time.Duration{
		"CARLINA_DATABASE_CONNECT_TIMEOUT":  cfg.DatabaseConnect,
		"CARLINA_DATABASE_HEALTH_TIMEOUT":   cfg.DatabaseHealth,
		"CARLINA_HTTP_READ_HEADER_TIMEOUT":  cfg.ReadHeaderTimeout,
		"CARLINA_HTTP_READ_TIMEOUT":         cfg.ReadTimeout,
		"CARLINA_HTTP_WRITE_TIMEOUT":        cfg.WriteTimeout,
		"CARLINA_HTTP_IDLE_TIMEOUT":         cfg.IdleTimeout,
		"CARLINA_SHUTDOWN_TIMEOUT":          cfg.ShutdownTimeout,
		"CARLINA_NEXTCLOUD_REQUEST_TIMEOUT": cfg.NextcloudRequestTimeout,
		"CARLINA_BROWSER_UPLOAD_TIMEOUT":    cfg.BrowserUploadTimeout,
	}
	for name, value := range timeouts {
		if value <= 0 {
			return fmt.Errorf("%s must be positive", name)
		}
	}
	if cfg.NextcloudRequestTimeout < time.Second || cfg.NextcloudRequestTimeout > 2*time.Minute {
		return fmt.Errorf("CARLINA_NEXTCLOUD_REQUEST_TIMEOUT must be between 1s and 2m")
	}
	if cfg.BrowserUploadTimeout < time.Minute || cfg.BrowserUploadTimeout > 2*time.Hour {
		return fmt.Errorf("CARLINA_BROWSER_UPLOAD_TIMEOUT must be between 1m and 2h")
	}
	if cfg.CredentialAuthorityTimeout < time.Second || cfg.CredentialAuthorityTimeout > 2*time.Minute {
		return fmt.Errorf("CARLINA_CREDENTIAL_AUTHORITY_TIMEOUT must be between 1s and 2m")
	}
	if cfg.ManagedCPUKeyFile != "" && (!filepath.IsAbs(cfg.ManagedCPUKeyFile) || cfg.ManagedCPUKeyFile == string(filepath.Separator)) {
		return fmt.Errorf("CARLINA_MANAGED_CPU_KEY_FILE must reference an absolute file path")
	}
	if cfg.NextcloudOriginalTimeout < 30*time.Second || cfg.NextcloudOriginalTimeout > 24*time.Hour {
		return fmt.Errorf("CARLINA_NEXTCLOUD_ORIGINAL_TIMEOUT must be between 30s and 24h")
	}
	if cfg.SourceOriginalTimeout < 30*time.Second || cfg.SourceOriginalTimeout > 24*time.Hour {
		return fmt.Errorf("CARLINA_SOURCE_ORIGINAL_TIMEOUT must be between 30s and 24h")
	}
	if cfg.NextcloudCleanupInterval < time.Minute || cfg.NextcloudCleanupInterval > 24*time.Hour {
		return fmt.Errorf("CARLINA_NEXTCLOUD_CLEANUP_INTERVAL must be between 1m and 24h")
	}
	if cfg.NextcloudReconcileInterval < time.Minute || cfg.NextcloudReconcileInterval > 7*24*time.Hour ||
		cfg.NextcloudReconcileInterval%time.Second != 0 {
		return fmt.Errorf("CARLINA_NEXTCLOUD_RECONCILE_INTERVAL must be a whole-second duration between 1m and 168h")
	}
	if cfg.NextcloudSchedulerInterval < time.Second || cfg.NextcloudSchedulerInterval > 15*time.Minute ||
		cfg.NextcloudSchedulerInterval%time.Second != 0 {
		return fmt.Errorf("CARLINA_NEXTCLOUD_SCHEDULER_INTERVAL must be a whole-second duration between 1s and 15m")
	}
	if cfg.NextcloudSchedulerInterval > cfg.NextcloudReconcileInterval {
		return fmt.Errorf("CARLINA_NEXTCLOUD_SCHEDULER_INTERVAL must not exceed CARLINA_NEXTCLOUD_RECONCILE_INTERVAL")
	}

	return nil
}

// validatePublicURL accepts http as well, for a gallery that is only reached
// inside a home network.
func validatePublicURL(value string) error {
	if value == "" {
		return nil
	}
	parsed, err := parseServiceURL("CARLINA_PUBLIC_URL", value)
	if err != nil {
		return err
	}
	if parsed.Path != "" && parsed.Path != "/" {
		return fmt.Errorf("CARLINA_PUBLIC_URL must not contain a path")
	}
	return nil
}

func validateServiceURL(name, value, environment string) error {
	if value == "" {
		return nil
	}
	parsed, err := parseServiceURL(name, value)
	if err != nil {
		return err
	}
	if parsed.Scheme != "https" && environment != "development" && environment != "test" {
		return fmt.Errorf("%s must use https outside development and test", name)
	}
	return nil
}

func parseServiceURL(name, value string) (*url.URL, error) {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme != "http" && parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil ||
		parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, fmt.Errorf("%s must be an absolute http(s) URL without credentials, query, or fragment", name)
	}
	return parsed, nil
}

func readInt32(lookup LookupEnv, name string, fallback int32) (int32, error) {
	value, ok := lookup(name)
	if !ok || strings.TrimSpace(value) == "" {
		return fallback, nil
	}
	parsed, err := strconv.ParseInt(strings.TrimSpace(value), 10, 32)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer: %w", name, err)
	}
	return int32(parsed), nil
}

func readInt64(lookup LookupEnv, name string, fallback int64) (int64, error) {
	value, ok := lookup(name)
	if !ok || strings.TrimSpace(value) == "" {
		return fallback, nil
	}
	parsed, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer: %w", name, err)
	}
	return parsed, nil
}

func readString(lookup LookupEnv, name, fallback string) string {
	if value, ok := lookup(name); ok && strings.TrimSpace(value) != "" {
		return strings.TrimSpace(value)
	}
	return fallback
}

func readBool(lookup LookupEnv, name string, fallback bool) (bool, error) {
	value, ok := lookup(name)
	if !ok || strings.TrimSpace(value) == "" {
		return fallback, nil
	}
	parsed, err := strconv.ParseBool(strings.TrimSpace(value))
	if err != nil {
		return false, fmt.Errorf("%s must be true or false", name)
	}
	return parsed, nil
}

func cleanOptionalPath(value string) string {
	if strings.TrimSpace(value) == "" {
		return ""
	}
	return filepath.Clean(value)
}

func readDuration(lookup LookupEnv, name string, fallback time.Duration) (time.Duration, error) {
	value, ok := lookup(name)
	if !ok || strings.TrimSpace(value) == "" {
		return fallback, nil
	}
	duration, err := time.ParseDuration(strings.TrimSpace(value))
	if err != nil {
		return 0, fmt.Errorf("%s must be a Go duration: %w", name, err)
	}
	return duration, nil
}

func lookupProcessEnvironment(name string) (string, bool) {
	// Kept in a small wrapper to keep os out of the rest of this package's API.
	return processLookupEnv(name)
}
