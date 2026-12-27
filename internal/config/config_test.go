package config

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestLoadWithLookupDefaults(t *testing.T) {
	t.Parallel()

	cfg, err := LoadWithLookup(mapLookup(nil))
	if err != nil {
		t.Fatalf("LoadWithLookup() error = %v", err)
	}

	if cfg.Environment != "development" {
		t.Errorf("Environment = %q, want development", cfg.Environment)
	}
	if cfg.ListenAddress != "127.0.0.1:8088" {
		t.Errorf("ListenAddress = %q, want 127.0.0.1:8088", cfg.ListenAddress)
	}
	if cfg.WebDirectory != filepath.Clean("web/build") {
		t.Errorf("WebDirectory = %q", cfg.WebDirectory)
	}
	if cfg.DerivativeDirectory != filepath.Clean("var/derivatives") {
		t.Errorf("DerivativeDirectory = %q", cfg.DerivativeDirectory)
	}
	if cfg.ManagedOriginalDirectory != "" || cfg.ManagedOriginalStoreKey != "local-originals" {
		t.Errorf("unexpected managed-original defaults: %+v", cfg)
	}
	if cfg.DerivativeStoreKey != "local-derivatives" || cfg.DerivativeMaxBytes != 512<<20 || cfg.ManagedOriginalMaxBytes != 2<<30 ||
		cfg.DerivativeRAMCacheBytes != DefaultDerivativeRAMCacheBytes || cfg.DerivativeRAMCacheMaxEntryBytes != DefaultDerivativeRAMCacheMaxEntryBytes ||
		!cfg.DerivativeRAMCacheWarming || cfg.DerivativeRAMCacheWarmRecentWindow != DefaultDerivativeRAMCacheWarmRecentWindow ||
		cfg.DerivativeRAMCacheWarmReconcileInterval != DefaultDerivativeRAMCacheWarmReconcileInterval ||
		cfg.BrowserUploadMaxBytes != 512<<20 || cfg.BrowserUploadSpoolDirectory != filepath.Clean("var/upload-spool") ||
		cfg.BrowserUploadChunkThreshold != 64<<20 || cfg.BrowserUploadTimeout != 30*time.Minute || cfg.BrowserUploadConcurrency != 2 {
		t.Errorf("unexpected managed storage defaults: %+v", cfg)
	}
	if cfg.EmbeddingMaxImageBytes != 64<<20 ||
		cfg.EmbeddingProbeInterval != 15*time.Minute ||
		cfg.SemanticSearchPerMinute != 20 || cfg.SemanticSearchConcurrency != 2 {
		t.Errorf("unexpected embedding defaults: %+v", cfg)
	}
	if cfg.DatabaseURL != "" || cfg.DatabaseMaxConns != 10 || cfg.DatabaseMinConns != 1 {
		t.Errorf("unexpected database defaults: %+v", cfg)
	}
	if cfg.MapProfile != "disabled" {
		t.Errorf("MapProfile = %q, want disabled", cfg.MapProfile)
	}
	if cfg.AuthCookieSecure || cfg.AuthSessionIdle != 60*24*time.Hour || cfg.AuthSessionAbsolute != 365*24*time.Hour ||
		cfg.AuthMapFilterTTL != 5*time.Minute || cfg.AuthPasswordConcurrency != 2 || cfg.AuthLoginFailureLimit != 5 || cfg.AuthLoginLockDuration != 15*time.Minute {
		t.Errorf("unexpected authentication defaults: %+v", cfg)
	}
	if cfg.PublicURL != "" || cfg.NextcloudURL != "" || cfg.NextcloudRequestTimeout != 15*time.Second ||
		cfg.NextcloudOriginalTimeout != 10*time.Minute || cfg.NextcloudOriginalMaxBytes != 2<<30 ||
		cfg.SourceOriginalTimeout != 10*time.Minute || cfg.SourceOriginalMaxBytes != 2<<30 ||
		cfg.LocalSourceRootsFile != "" ||
		cfg.NextcloudConcurrency != 8 || cfg.NextcloudCleanupInterval != 5*time.Minute ||
		cfg.NextcloudReconcileInterval != 15*time.Minute || cfg.NextcloudSchedulerInterval != 30*time.Second ||
		cfg.NextcloudScheduleBatch != 20 ||
		cfg.CredentialKeyFile != "" || cfg.CredentialKeyID != "primary" ||
		cfg.CredentialPreviousKeysFile != "" || cfg.CredentialAuthorityTimeout != 15*time.Second {
		t.Errorf("unexpected external service defaults: %+v", cfg)
	}
	if cfg.ShutdownTimeout != 15*time.Second {
		t.Errorf("ShutdownTimeout = %s, want 15s", cfg.ShutdownTimeout)
	}
}

func TestLoadWithLookupOverrides(t *testing.T) {
	t.Parallel()

	cfg, err := LoadWithLookup(mapLookup(map[string]string{
		"CARLINA_ENVIRONMENT":                                  "staging",
		"CARLINA_HTTP_ADDRESS":                                 "0.0.0.0:9090",
		"CARLINA_WEB_DIRECTORY":                                "public",
		"CARLINA_DERIVATIVE_DIRECTORY":                         "media/derivatives",
		"CARLINA_DERIVATIVE_STORE_KEY":                         "test-derivatives",
		"CARLINA_DERIVATIVE_MAX_BYTES":                         "52428800",
		"CARLINA_DERIVATIVE_RAM_CACHE_BYTES":                   "1073741824",
		"CARLINA_DERIVATIVE_RAM_CACHE_MAX_ENTRY_BYTES":         "67108864",
		"CARLINA_DERIVATIVE_RAM_CACHE_WARMING":                 "false",
		"CARLINA_DERIVATIVE_RAM_CACHE_WARM_RECENT_WINDOW":      "72h",
		"CARLINA_DERIVATIVE_RAM_CACHE_WARM_RECONCILE_INTERVAL": "2m",
		"CARLINA_MANAGED_ORIGINAL_DIRECTORY":                   "media/originals",
		"CARLINA_MANAGED_ORIGINAL_STORE_KEY":                   "test-originals",
		"CARLINA_MANAGED_ORIGINAL_MAX_BYTES":                   "1048576",
		"CARLINA_BROWSER_UPLOAD_MAX_BYTES":                     "524288",
		"CARLINA_BROWSER_UPLOAD_SPOOL_DIRECTORY":               "media/upload-spool",
		"CARLINA_BROWSER_UPLOAD_CHUNK_THRESHOLD":               "8388608",
		"CARLINA_BROWSER_UPLOAD_TIMEOUT":                       "20m",
		"CARLINA_BROWSER_UPLOAD_CONCURRENCY":                   "3",
		"CARLINA_EMBEDDING_MAX_IMAGE_BYTES":                    "33554432",
		"CARLINA_EMBEDDING_PROBE_INTERVAL":                     "20m",
		"CARLINA_SEMANTIC_SEARCH_PER_MINUTE":                   "45",
		"CARLINA_SEMANTIC_SEARCH_CONCURRENCY":                  "4",
		"CARLINA_DATABASE_URL":                                 "postgresql://example.invalid/carlina",
		"CARLINA_DATABASE_MAX_CONNECTIONS":                     "8",
		"CARLINA_DATABASE_MIN_CONNECTIONS":                     "2",
		"CARLINA_PUBLIC_URL":                                   "https://gallery.example.com/",
		"CARLINA_NEXTCLOUD_URL":                                "https://cloud.example.com/nextcloud/",
		"CARLINA_CREDENTIAL_KEY_FILE":                          "secrets/credential.key",
		"CARLINA_CREDENTIAL_KEY_ID":                            "primary-2026",
		"CARLINA_CREDENTIAL_PREVIOUS_KEYS_FILE":                "secrets/previous-keys.json",
		"CARLINA_CREDENTIAL_AUTHORITY_TIMEOUT":                 "20s",
		"CARLINA_NEXTCLOUD_REQUEST_TIMEOUT":                    "20s",
		"CARLINA_NEXTCLOUD_ORIGINAL_TIMEOUT":                   "12m",
		"CARLINA_NEXTCLOUD_ORIGINAL_MAX_BYTES":                 "2097152",
		"CARLINA_SOURCE_ORIGINAL_TIMEOUT":                      "13m",
		"CARLINA_SOURCE_ORIGINAL_MAX_BYTES":                    "3145728",
		"CARLINA_LOCAL_SOURCE_ROOTS_FILE":                      "config/source-roots.json",
		"CARLINA_NEXTCLOUD_REMOTE_CONCURRENCY":                 "6",
		"CARLINA_NEXTCLOUD_CLEANUP_INTERVAL":                   "7m",
		"CARLINA_NEXTCLOUD_RECONCILE_INTERVAL":                 "30m",
		"CARLINA_NEXTCLOUD_SCHEDULER_INTERVAL":                 "45s",
		"CARLINA_NEXTCLOUD_SCHEDULE_BATCH":                     "31",
		"CARLINA_AUTH_COOKIE_SECURE":                           "true",
		"CARLINA_AUTH_SESSION_IDLE_TIMEOUT":                    "45m",
		"CARLINA_AUTH_SESSION_ABSOLUTE_TIMEOUT":                "12h",
		"CARLINA_AUTH_MAP_FILTER_TTL":                          "4m",
		"CARLINA_AUTH_PASSWORD_CONCURRENCY":                    "3",
		"CARLINA_AUTH_LOGIN_FAILURE_LIMIT":                     "7",
		"CARLINA_AUTH_LOGIN_LOCK_DURATION":                     "20m",
		"CARLINA_MAP_PROFILE":                                  "disabled",
		"CARLINA_LOG_FORMAT":                                   "json",
		"CARLINA_HTTP_READ_TIMEOUT":                            "45s",
	}))
	if err != nil {
		t.Fatalf("LoadWithLookup() error = %v", err)
	}

	if cfg.Environment != "staging" || cfg.ListenAddress != "0.0.0.0:9090" {
		t.Fatalf("unexpected overrides: %+v", cfg)
	}
	if cfg.LogFormat != "json" || cfg.ReadTimeout != 45*time.Second {
		t.Fatalf("unexpected logging/timeout overrides: %+v", cfg)
	}
	if cfg.DatabaseMaxConns != 8 || cfg.DatabaseMinConns != 2 {
		t.Fatalf("unexpected database overrides: %+v", cfg)
	}
	if cfg.PublicURL != "https://gallery.example.com" || cfg.NextcloudURL != "https://cloud.example.com/nextcloud" ||
		cfg.CredentialKeyFile != filepath.Clean("secrets/credential.key") || cfg.CredentialKeyID != "primary-2026" ||
		cfg.CredentialPreviousKeysFile != filepath.Clean("secrets/previous-keys.json") ||
		cfg.CredentialAuthorityTimeout != 20*time.Second ||
		cfg.NextcloudRequestTimeout != 20*time.Second || cfg.NextcloudOriginalTimeout != 12*time.Minute ||
		cfg.NextcloudOriginalMaxBytes != 2097152 || cfg.SourceOriginalTimeout != 13*time.Minute ||
		cfg.SourceOriginalMaxBytes != 3145728 || cfg.LocalSourceRootsFile != filepath.Clean("config/source-roots.json") ||
		cfg.NextcloudConcurrency != 6 || cfg.NextcloudCleanupInterval != 7*time.Minute ||
		cfg.NextcloudReconcileInterval != 30*time.Minute || cfg.NextcloudSchedulerInterval != 45*time.Second ||
		cfg.NextcloudScheduleBatch != 31 ||
		!cfg.AuthCookieSecure || cfg.AuthSessionIdle != 45*time.Minute || cfg.AuthSessionAbsolute != 12*time.Hour ||
		cfg.AuthMapFilterTTL != 4*time.Minute || cfg.AuthPasswordConcurrency != 3 || cfg.AuthLoginFailureLimit != 7 || cfg.AuthLoginLockDuration != 20*time.Minute {
		t.Fatalf("unexpected identity/external overrides: %+v", cfg)
	}
	if cfg.ManagedOriginalDirectory != filepath.Clean("media/originals") ||
		cfg.ManagedOriginalStoreKey != "test-originals" || cfg.DerivativeStoreKey != "test-derivatives" ||
		cfg.DerivativeMaxBytes != 52428800 || cfg.DerivativeRAMCacheBytes != 1073741824 || cfg.DerivativeRAMCacheMaxEntryBytes != 67108864 || cfg.DerivativeRAMCacheWarming ||
		cfg.DerivativeRAMCacheWarmRecentWindow != 72*time.Hour || cfg.DerivativeRAMCacheWarmReconcileInterval != 2*time.Minute || cfg.ManagedOriginalMaxBytes != 1048576 ||
		cfg.BrowserUploadMaxBytes != 524288 || cfg.BrowserUploadSpoolDirectory != filepath.Clean("media/upload-spool") ||
		cfg.BrowserUploadChunkThreshold != 8388608 || cfg.BrowserUploadTimeout != 20*time.Minute ||
		cfg.BrowserUploadConcurrency != 3 {
		t.Fatalf("unexpected managed storage overrides: %+v", cfg)
	}
	if cfg.EmbeddingMaxImageBytes != 33554432 ||
		cfg.EmbeddingProbeInterval != 20*time.Minute ||
		cfg.SemanticSearchPerMinute != 45 || cfg.SemanticSearchConcurrency != 4 {
		t.Fatalf("unexpected embedding overrides: %+v", cfg)
	}
}

func TestLoadWithLookupDerivativeRAMCacheWarmingBounds(t *testing.T) {
	t.Parallel()
	for name, values := range map[string]map[string]string{
		"window too short":   {"CARLINA_DERIVATIVE_RAM_CACHE_WARM_RECENT_WINDOW": "59m"},
		"window too long":    {"CARLINA_DERIVATIVE_RAM_CACHE_WARM_RECENT_WINDOW": "8761h"},
		"interval too short": {"CARLINA_DERIVATIVE_RAM_CACHE_WARM_RECONCILE_INTERVAL": "29s"},
		"interval too long":  {"CARLINA_DERIVATIVE_RAM_CACHE_WARM_RECONCILE_INTERVAL": "25h"},
	} {
		name, values := name, values
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := LoadWithLookup(mapLookup(values)); err == nil {
				t.Fatal("LoadWithLookup() succeeded for invalid RAM cache warming bounds")
			}
		})
	}
}

func TestLoadWithLookupSourceDeliveryUsesLegacyDefaults(t *testing.T) {
	t.Parallel()

	cfg, err := LoadWithLookup(mapLookup(map[string]string{
		"CARLINA_NEXTCLOUD_ORIGINAL_TIMEOUT":   "12m",
		"CARLINA_NEXTCLOUD_ORIGINAL_MAX_BYTES": "2097152",
	}))
	if err != nil {
		t.Fatalf("LoadWithLookup() error = %v", err)
	}
	if cfg.SourceOriginalTimeout != 12*time.Minute || cfg.SourceOriginalMaxBytes != 2097152 {
		t.Fatalf("generic source delivery limits = %s, %d; want legacy values", cfg.SourceOriginalTimeout, cfg.SourceOriginalMaxBytes)
	}
}

func TestLoadWithLookupCredentialAuthorityTimeoutAcceptsClosedBounds(t *testing.T) {
	t.Parallel()

	for name, want := range map[string]time.Duration{
		"minimum": time.Second,
		"maximum": 2 * time.Minute,
	} {
		name, want := name, want
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cfg, err := LoadWithLookup(mapLookup(map[string]string{
				"CARLINA_CREDENTIAL_AUTHORITY_TIMEOUT": want.String(),
			}))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.CredentialAuthorityTimeout != want {
				t.Fatalf("CredentialAuthorityTimeout = %s, want %s", cfg.CredentialAuthorityTimeout, want)
			}
		})
	}
}

func TestLoadWithLookupIgnoresRetiredEmbeddingManifestEnvironment(t *testing.T) {
	t.Parallel()

	cfg, err := LoadWithLookup(mapLookup(map[string]string{
		"CARLINA_EMBEDDING_CONFIG_FILE": ".",
	}))
	if err != nil {
		t.Fatalf("LoadWithLookup() error = %v", err)
	}
	if cfg.DatabaseURL != "" {
		t.Fatalf("DatabaseURL = %q, want empty", cfg.DatabaseURL)
	}
}

func TestLoadWithLookupAllowsDatabaseOnlyMaintenanceWithoutCredentialKey(t *testing.T) {
	t.Parallel()

	cfg, err := LoadWithLookup(mapLookup(map[string]string{
		"CARLINA_DATABASE_URL": "postgresql://example.invalid/carlina",
	}))
	if err != nil {
		t.Fatalf("LoadWithLookup() error = %v", err)
	}
	if cfg.DatabaseURL == "" || cfg.CredentialKeyFile != "" {
		t.Fatalf("database-only configuration = %+v", cfg)
	}
}

func TestLoadWithLookupRejectsInvalidValues(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		values  map[string]string
		wantErr string
	}{
		{name: "environment", values: map[string]string{"CARLINA_ENVIRONMENT": "prod"}, wantErr: "CARLINA_ENVIRONMENT"},
		{name: "address", values: map[string]string{"CARLINA_HTTP_ADDRESS": "localhost"}, wantErr: "host:port"},
		{name: "port", values: map[string]string{"CARLINA_HTTP_ADDRESS": "localhost:70000"}, wantErr: "port"},
		{name: "duration", values: map[string]string{"CARLINA_HTTP_READ_TIMEOUT": "soon"}, wantErr: "Go duration"},
		{name: "credential authority timeout too short", values: map[string]string{"CARLINA_CREDENTIAL_AUTHORITY_TIMEOUT": "999ms"}, wantErr: "CREDENTIAL_AUTHORITY_TIMEOUT"},
		{name: "credential authority timeout too long", values: map[string]string{"CARLINA_CREDENTIAL_AUTHORITY_TIMEOUT": "121s"}, wantErr: "CREDENTIAL_AUTHORITY_TIMEOUT"},
		{name: "log format", values: map[string]string{"CARLINA_LOG_FORMAT": "pretty"}, wantErr: "CARLINA_LOG_FORMAT"},
		{name: "staging database", values: map[string]string{"CARLINA_ENVIRONMENT": "staging"}, wantErr: "CARLINA_DATABASE_URL"},
		{name: "database max", values: map[string]string{"CARLINA_DATABASE_MAX_CONNECTIONS": "0"}, wantErr: "MAX_CONNECTIONS"},
		{name: "database minimum", values: map[string]string{"CARLINA_DATABASE_MIN_CONNECTIONS": "11"}, wantErr: "MIN_CONNECTIONS"},
		{name: "database integer", values: map[string]string{"CARLINA_DATABASE_MAX_CONNECTIONS": "many"}, wantErr: "integer"},
		{name: "original path", values: map[string]string{"CARLINA_MANAGED_ORIGINAL_DIRECTORY": "."}, wantErr: "ORIGINAL_DIRECTORY"},
		{name: "original key", values: map[string]string{"CARLINA_MANAGED_ORIGINAL_STORE_KEY": "Bad Key"}, wantErr: "ORIGINAL_STORE_KEY"},
		{name: "derivative key", values: map[string]string{"CARLINA_DERIVATIVE_STORE_KEY": "Bad Key"}, wantErr: "DERIVATIVE_STORE_KEY"},
		{name: "derivative byte limit", values: map[string]string{"CARLINA_DERIVATIVE_MAX_BYTES": "0"}, wantErr: "DERIVATIVE_MAX_BYTES"},
		{name: "derivative RAM cache byte limit", values: map[string]string{"CARLINA_DERIVATIVE_RAM_CACHE_BYTES": "-1"}, wantErr: "DERIVATIVE_RAM_CACHE_BYTES"},
		{name: "derivative RAM cache byte ceiling", values: map[string]string{"CARLINA_DERIVATIVE_RAM_CACHE_BYTES": "4294967297"}, wantErr: "DERIVATIVE_RAM_CACHE_BYTES"},
		{name: "derivative RAM cache entry limit", values: map[string]string{"CARLINA_DERIVATIVE_RAM_CACHE_MAX_ENTRY_BYTES": "0"}, wantErr: "RAM_CACHE_MAX_ENTRY_BYTES"},
		{name: "derivative RAM cache entry ceiling", values: map[string]string{"CARLINA_DERIVATIVE_RAM_CACHE_MAX_ENTRY_BYTES": "2147483649"}, wantErr: "RAM_CACHE_MAX_ENTRY_BYTES"},
		{name: "derivative RAM cache cross-field limit", values: map[string]string{"CARLINA_DERIVATIVE_RAM_CACHE_BYTES": "1048576", "CARLINA_DERIVATIVE_RAM_CACHE_MAX_ENTRY_BYTES": "1048577"}, wantErr: "must not exceed"},
		{name: "embedding image byte limit", values: map[string]string{"CARLINA_EMBEDDING_MAX_IMAGE_BYTES": "1024"}, wantErr: "EMBEDDING_MAX_IMAGE_BYTES"},
		{name: "embedding image byte integer", values: map[string]string{"CARLINA_EMBEDDING_MAX_IMAGE_BYTES": "large"}, wantErr: "integer"},
		{name: "embedding probe interval", values: map[string]string{"CARLINA_EMBEDDING_PROBE_INTERVAL": "30s"}, wantErr: "EMBEDDING_PROBE_INTERVAL"},
		{name: "semantic search rate", values: map[string]string{"CARLINA_SEMANTIC_SEARCH_PER_MINUTE": "0"}, wantErr: "SEMANTIC_SEARCH_PER_MINUTE"},
		{name: "semantic search concurrency", values: map[string]string{"CARLINA_SEMANTIC_SEARCH_CONCURRENCY": "0"}, wantErr: "SEMANTIC_SEARCH_CONCURRENCY"},
		{name: "duplicate store keys", values: map[string]string{"CARLINA_MANAGED_ORIGINAL_STORE_KEY": "same", "CARLINA_DERIVATIVE_STORE_KEY": "same"}, wantErr: "must be distinct"},
		{name: "original byte limit", values: map[string]string{"CARLINA_MANAGED_ORIGINAL_MAX_BYTES": "0"}, wantErr: "MAX_BYTES"},
		{name: "original byte integer", values: map[string]string{"CARLINA_MANAGED_ORIGINAL_MAX_BYTES": "huge"}, wantErr: "integer"},
		{name: "map profile", values: map[string]string{"CARLINA_MAP_PROFILE": "mystery"}, wantErr: "MAP_PROFILE"},
		{name: "fixture in staging", values: map[string]string{"CARLINA_ENVIRONMENT": "staging", "CARLINA_DATABASE_URL": "postgresql://example.invalid/carlina", "CARLINA_MAP_PROFILE": "local-fixture"}, wantErr: "only in development or test"},
		{name: "public URL", values: map[string]string{"CARLINA_PUBLIC_URL": "relative"}, wantErr: "CARLINA_PUBLIC_URL"},
		{name: "public URL path", values: map[string]string{"CARLINA_PUBLIC_URL": "http://localhost/gallery"}, wantErr: "must not contain a path"},
		{name: "nextcloud insecure staging", values: map[string]string{"CARLINA_ENVIRONMENT": "staging", "CARLINA_DATABASE_URL": "postgresql://example.invalid/carlina", "CARLINA_CREDENTIAL_KEY_FILE": "key", "CARLINA_NEXTCLOUD_URL": "http://cloud.example.com"}, wantErr: "must use https"},
		{name: "relative photo directory", values: map[string]string{"CARLINA_PHOTO_DIRECTORY": "photos"}, wantErr: "PHOTO_DIRECTORY"},
		{name: "two lists of photo folders", values: map[string]string{"CARLINA_PHOTO_DIRECTORY": "/photos", "CARLINA_LOCAL_SOURCE_ROOTS_FILE": "/roots.json"}, wantErr: "cannot be combined"},
		{name: "nextcloud database", values: map[string]string{"CARLINA_NEXTCLOUD_URL": "http://localhost:8080", "CARLINA_CREDENTIAL_KEY_FILE": "key"}, wantErr: "CARLINA_DATABASE_URL"},
		{name: "nextcloud credential key", values: map[string]string{"CARLINA_NEXTCLOUD_URL": "http://localhost:8080", "CARLINA_DATABASE_URL": "postgresql://example.invalid/carlina"}, wantErr: "CARLINA_CREDENTIAL_KEY_FILE"},
		{name: "nextcloud request timeout", values: map[string]string{"CARLINA_NEXTCLOUD_REQUEST_TIMEOUT": "500ms"}, wantErr: "REQUEST_TIMEOUT"},
		{name: "nextcloud original timeout", values: map[string]string{"CARLINA_NEXTCLOUD_ORIGINAL_TIMEOUT": "10s"}, wantErr: "ORIGINAL_TIMEOUT"},
		{name: "nextcloud original byte limit", values: map[string]string{"CARLINA_NEXTCLOUD_ORIGINAL_MAX_BYTES": "0"}, wantErr: "ORIGINAL_MAX_BYTES"},
		{name: "source original timeout", values: map[string]string{"CARLINA_SOURCE_ORIGINAL_TIMEOUT": "10s"}, wantErr: "SOURCE_ORIGINAL_TIMEOUT"},
		{name: "source original byte limit", values: map[string]string{"CARLINA_SOURCE_ORIGINAL_MAX_BYTES": "0"}, wantErr: "SOURCE_ORIGINAL_MAX_BYTES"},
		{name: "browser upload byte limit", values: map[string]string{"CARLINA_BROWSER_UPLOAD_MAX_BYTES": "0"}, wantErr: "BROWSER_UPLOAD_MAX_BYTES"},
		{name: "browser upload exceeds managed", values: map[string]string{"CARLINA_MANAGED_ORIGINAL_MAX_BYTES": "1048576", "CARLINA_BROWSER_UPLOAD_MAX_BYTES": "1048577"}, wantErr: "BROWSER_UPLOAD_MAX_BYTES"},
		{name: "browser upload spool path", values: map[string]string{"CARLINA_BROWSER_UPLOAD_SPOOL_DIRECTORY": "."}, wantErr: "BROWSER_UPLOAD_SPOOL_DIRECTORY"},
		{name: "browser upload chunk threshold", values: map[string]string{"CARLINA_BROWSER_UPLOAD_CHUNK_THRESHOLD": "1048576"}, wantErr: "BROWSER_UPLOAD_CHUNK_THRESHOLD"},
		{name: "browser upload timeout", values: map[string]string{"CARLINA_BROWSER_UPLOAD_TIMEOUT": "30s"}, wantErr: "BROWSER_UPLOAD_TIMEOUT"},
		{name: "browser upload concurrency", values: map[string]string{"CARLINA_BROWSER_UPLOAD_CONCURRENCY": "0"}, wantErr: "BROWSER_UPLOAD_CONCURRENCY"},
		{name: "local roots database", values: map[string]string{"CARLINA_LOCAL_SOURCE_ROOTS_FILE": "roots.json"}, wantErr: "CARLINA_DATABASE_URL"},
		{name: "local roots path", values: map[string]string{"CARLINA_LOCAL_SOURCE_ROOTS_FILE": ".", "CARLINA_DATABASE_URL": "postgresql://example.invalid/carlina", "CARLINA_CREDENTIAL_KEY_FILE": "key"}, wantErr: "CARLINA_LOCAL_SOURCE_ROOTS_FILE"},
		{name: "nextcloud concurrency", values: map[string]string{"CARLINA_NEXTCLOUD_REMOTE_CONCURRENCY": "0"}, wantErr: "REMOTE_CONCURRENCY"},
		{name: "nextcloud cleanup interval", values: map[string]string{"CARLINA_NEXTCLOUD_CLEANUP_INTERVAL": "30s"}, wantErr: "CLEANUP_INTERVAL"},
		{name: "nextcloud reconcile interval", values: map[string]string{"CARLINA_NEXTCLOUD_RECONCILE_INTERVAL": "30s"}, wantErr: "RECONCILE_INTERVAL"},
		{name: "nextcloud scheduler interval", values: map[string]string{"CARLINA_NEXTCLOUD_SCHEDULER_INTERVAL": "500ms"}, wantErr: "SCHEDULER_INTERVAL"},
		{name: "nextcloud scheduler exceeds reconcile", values: map[string]string{"CARLINA_NEXTCLOUD_RECONCILE_INTERVAL": "1m", "CARLINA_NEXTCLOUD_SCHEDULER_INTERVAL": "2m"}, wantErr: "must not exceed"},
		{name: "nextcloud schedule batch", values: map[string]string{"CARLINA_NEXTCLOUD_SCHEDULE_BATCH": "0"}, wantErr: "SCHEDULE_BATCH"},
		{name: "secure cookie over http", values: map[string]string{"CARLINA_PUBLIC_URL": "http://localhost:8088", "CARLINA_AUTH_COOKIE_SECURE": "true"}, wantErr: "requires an https"},
		{name: "cookie boolean", values: map[string]string{"CARLINA_AUTH_COOKIE_SECURE": "sometimes"}, wantErr: "true or false"},
		{name: "session idle", values: map[string]string{"CARLINA_AUTH_SESSION_IDLE_TIMEOUT": "30s"}, wantErr: "IDLE_TIMEOUT"},
		{name: "session absolute", values: map[string]string{"CARLINA_AUTH_SESSION_IDLE_TIMEOUT": "2h", "CARLINA_AUTH_SESSION_ABSOLUTE_TIMEOUT": "1h"}, wantErr: "ABSOLUTE_TIMEOUT"},
		{name: "map filter TTL", values: map[string]string{"CARLINA_AUTH_MAP_FILTER_TTL": "2h"}, wantErr: "MAP_FILTER_TTL"},
		{name: "login failures", values: map[string]string{"CARLINA_AUTH_LOGIN_FAILURE_LIMIT": "1"}, wantErr: "FAILURE_LIMIT"},
		{name: "password concurrency", values: map[string]string{"CARLINA_AUTH_PASSWORD_CONCURRENCY": "0"}, wantErr: "PASSWORD_CONCURRENCY"},
		{name: "login lock", values: map[string]string{"CARLINA_AUTH_LOGIN_LOCK_DURATION": "10s"}, wantErr: "LOCK_DURATION"},
		{name: "credential key ID", values: map[string]string{"CARLINA_CREDENTIAL_KEY_FILE": "key", "CARLINA_CREDENTIAL_KEY_ID": "Bad Key"}, wantErr: "CREDENTIAL_KEY_ID"},
		{name: "previous credential manifest needs active key", values: map[string]string{"CARLINA_CREDENTIAL_PREVIOUS_KEYS_FILE": "keys.json"}, wantErr: "PREVIOUS_KEYS_FILE requires"},
		{name: "previous credential manifest path", values: map[string]string{"CARLINA_CREDENTIAL_KEY_FILE": "key", "CARLINA_CREDENTIAL_PREVIOUS_KEYS_FILE": "."}, wantErr: "PREVIOUS_KEYS_FILE"},
		{name: "production active credential key reference", values: map[string]string{"CARLINA_ENVIRONMENT": "production", "CARLINA_DATABASE_URL": "postgresql://example.invalid/carlina", "CARLINA_PUBLIC_URL": "https://gallery.example.com", "CARLINA_CREDENTIAL_KEY_FILE": "key"}, wantErr: "CREDENTIAL_KEY_FILE must be an absolute"},
		{name: "production previous credential manifest reference", values: map[string]string{"CARLINA_ENVIRONMENT": "production", "CARLINA_DATABASE_URL": "postgresql://example.invalid/carlina", "CARLINA_PUBLIC_URL": "https://gallery.example.com", "CARLINA_CREDENTIAL_KEY_FILE": "/var/lib/carlina/key", "CARLINA_CREDENTIAL_PREVIOUS_KEYS_FILE": "keys.json"}, wantErr: "PREVIOUS_KEYS_FILE must be an absolute"},
		{name: "production upload spool reference", values: map[string]string{"CARLINA_ENVIRONMENT": "production", "CARLINA_DATABASE_URL": "postgresql://example.invalid/carlina", "CARLINA_PUBLIC_URL": "https://gallery.example.com", "CARLINA_BROWSER_UPLOAD_SPOOL_DIRECTORY": "upload-spool"}, wantErr: "BROWSER_UPLOAD_SPOOL_DIRECTORY must be an absolute"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, err := LoadWithLookup(mapLookup(test.values))
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("error = %v, want containing %q", err, test.wantErr)
			}
		})
	}
}

func TestLoadWithLookupDerivativeRAMCacheZeroOffAndClosedBounds(t *testing.T) {
	t.Parallel()

	for name, values := range map[string]map[string]string{
		"zero off": {
			"CARLINA_DERIVATIVE_RAM_CACHE_BYTES":           "0",
			"CARLINA_DERIVATIVE_RAM_CACHE_MAX_ENTRY_BYTES": "1",
		},
		"maximum enabled": {
			"CARLINA_DERIVATIVE_RAM_CACHE_BYTES":           "4294967296",
			"CARLINA_DERIVATIVE_RAM_CACHE_MAX_ENTRY_BYTES": "2147483648",
		},
	} {
		name, values := name, values
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg, err := LoadWithLookup(mapLookup(values))
			if err != nil {
				t.Fatal(err)
			}
			if values["CARLINA_DERIVATIVE_RAM_CACHE_BYTES"] == "0" && cfg.DerivativeRAMCacheBytes != 0 {
				t.Fatalf("cache capacity = %d, want disabled", cfg.DerivativeRAMCacheBytes)
			}
			if cfg.DerivativeRAMCacheMaxEntryBytes != mustInt64(values["CARLINA_DERIVATIVE_RAM_CACHE_MAX_ENTRY_BYTES"]) {
				t.Fatalf("cache max entry = %d", cfg.DerivativeRAMCacheMaxEntryBytes)
			}
		})
	}
}

func TestLoadWithLookupOpenVectorMapConfig(t *testing.T) {
	t.Parallel()

	values := openVectorMapValues()
	values["CARLINA_MAP_ATTRIBUTION"] = "  Open data contributors  "
	cfg, err := LoadWithLookup(mapLookup(values))
	if err != nil {
		t.Fatalf("LoadWithLookup() error = %v", err)
	}
	if cfg.MapProfile != "open-vector" || cfg.MapOpenVector == nil {
		t.Fatalf("map configuration = %+v", cfg)
	}
	profile := cfg.MapOpenVector
	if profile.StylePath != "/maps/open/style.json" || profile.Attribution != "Open data contributors" ||
		profile.AttributionURL != "https://example.test/credits" || profile.Center != [2]float64{19.5, 50.1} || profile.InitialZoom != 6.5 {
		t.Fatalf("parsed map profile = %+v", profile)
	}
	if profile.Bounds == nil || *profile.Bounds != [4]float64{14, 48, 25, 55} || profile.MinZoom == nil || *profile.MinZoom != 3 || profile.MaxZoom == nil || *profile.MaxZoom != 18 {
		t.Fatalf("parsed map camera limits = %+v", profile)
	}
}

func TestLoadWithLookupOpenVectorMapProductionConfig(t *testing.T) {
	t.Parallel()

	values := openVectorMapValues()
	values["CARLINA_ENVIRONMENT"] = "production"
	values["CARLINA_DATABASE_URL"] = "postgresql://example.invalid/carlina"
	values["CARLINA_PUBLIC_URL"] = "https://gallery.example.com"
	values["CARLINA_BROWSER_UPLOAD_SPOOL_DIRECTORY"] = "/var/lib/carlina-gallery/staging/browser-uploads"
	if _, err := LoadWithLookup(mapLookup(values)); err != nil {
		t.Fatalf("production open-vector configuration rejected: %v", err)
	}
}

func TestLoadWithLookupOpenVectorMapIgnoresMapValuesWhenDisabled(t *testing.T) {
	t.Parallel()

	values := map[string]string{
		"CARLINA_MAP_PROFILE":      "disabled",
		"CARLINA_MAP_STYLE_PATH":   "https://unsafe.example/style.json",
		"CARLINA_MAP_CENTER":       "NaN,Inf",
		"CARLINA_MAP_INITIAL_ZOOM": "not-a-number",
	}
	cfg, err := LoadWithLookup(mapLookup(values))
	if err != nil {
		t.Fatalf("disabled map configuration rejected: %v", err)
	}
	if cfg.MapOpenVector != nil {
		t.Fatalf("disabled map profile unexpectedly parsed: %+v", cfg.MapOpenVector)
	}
}

func TestLoadWithLookupRejectsInvalidOpenVectorMapConfig(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		mutate    func(map[string]string)
		wantError string
		leak      string
	}{
		{name: "style missing", mutate: func(values map[string]string) { delete(values, "CARLINA_MAP_STYLE_PATH") }, wantError: "MAP_STYLE_PATH"},
		{name: "style external", mutate: func(values map[string]string) { values["CARLINA_MAP_STYLE_PATH"] = "https://tiles.example/style.json" }, wantError: "MAP_STYLE_PATH", leak: "tiles.example"},
		{name: "style scheme relative", mutate: func(values map[string]string) { values["CARLINA_MAP_STYLE_PATH"] = "//tiles.example/style.json" }, wantError: "MAP_STYLE_PATH", leak: "tiles.example"},
		{name: "style traversal", mutate: func(values map[string]string) { values["CARLINA_MAP_STYLE_PATH"] = "/maps/../style.json" }, wantError: "MAP_STYLE_PATH"},
		{name: "style dot segment", mutate: func(values map[string]string) { values["CARLINA_MAP_STYLE_PATH"] = "/maps/./style.json" }, wantError: "MAP_STYLE_PATH"},
		{name: "style repeated segment", mutate: func(values map[string]string) { values["CARLINA_MAP_STYLE_PATH"] = "/maps//style.json" }, wantError: "MAP_STYLE_PATH"},
		{name: "style encoded", mutate: func(values map[string]string) { values["CARLINA_MAP_STYLE_PATH"] = "/maps/style%2Ejson" }, wantError: "MAP_STYLE_PATH"},
		{name: "style query", mutate: func(values map[string]string) { values["CARLINA_MAP_STYLE_PATH"] = "/maps/style.json?token=secret" }, wantError: "MAP_STYLE_PATH", leak: "secret"},
		{name: "style too long", mutate: func(values map[string]string) { values["CARLINA_MAP_STYLE_PATH"] = "/" + strings.Repeat("x", 1024) }, wantError: "MAP_STYLE_PATH"},
		{name: "style invalid UTF-8", mutate: func(values map[string]string) { values["CARLINA_MAP_STYLE_PATH"] = string([]byte{'/', 0xff}) }, wantError: "MAP_STYLE_PATH"},
		{name: "style non-ASCII", mutate: func(values map[string]string) { values["CARLINA_MAP_STYLE_PATH"] = "/maps/żółć.json" }, wantError: "MAP_STYLE_PATH"},
		{name: "style environment quote", mutate: func(values map[string]string) { values["CARLINA_MAP_STYLE_PATH"] = "/maps/'style'.json" }, wantError: "MAP_STYLE_PATH"},
		{name: "center missing", mutate: func(values map[string]string) { delete(values, "CARLINA_MAP_CENTER") }, wantError: "MAP_CENTER"},
		{name: "center nonfinite", mutate: func(values map[string]string) { values["CARLINA_MAP_CENTER"] = "NaN,50" }, wantError: "MAP_CENTER"},
		{name: "center longitude range", mutate: func(values map[string]string) { values["CARLINA_MAP_CENTER"] = "181,50" }, wantError: "MAP_CENTER"},
		{name: "center latitude range", mutate: func(values map[string]string) { values["CARLINA_MAP_CENTER"] = "19,86" }, wantError: "MAP_CENTER"},
		{name: "center parse ambiguity", mutate: func(values map[string]string) { values["CARLINA_MAP_CENTER"] = "19,50,1" }, wantError: "MAP_CENTER"},
		{name: "initial zoom missing", mutate: func(values map[string]string) { delete(values, "CARLINA_MAP_INITIAL_ZOOM") }, wantError: "INITIAL_ZOOM"},
		{name: "initial zoom nonfinite", mutate: func(values map[string]string) { values["CARLINA_MAP_INITIAL_ZOOM"] = "Inf" }, wantError: "INITIAL_ZOOM"},
		{name: "initial zoom range", mutate: func(values map[string]string) { values["CARLINA_MAP_INITIAL_ZOOM"] = "23" }, wantError: "INITIAL_ZOOM"},
		{name: "bounds parse", mutate: func(values map[string]string) { values["CARLINA_MAP_BOUNDS"] = "1,2,3" }, wantError: "MAP_BOUNDS"},
		{name: "bounds nonfinite", mutate: func(values map[string]string) { values["CARLINA_MAP_BOUNDS"] = "-180,-85,Inf,85" }, wantError: "MAP_BOUNDS"},
		{name: "bounds longitude range", mutate: func(values map[string]string) { values["CARLINA_MAP_BOUNDS"] = "-181,-85,180,85" }, wantError: "MAP_BOUNDS"},
		{name: "bounds inverted", mutate: func(values map[string]string) { values["CARLINA_MAP_BOUNDS"] = "20,-85,10,85" }, wantError: "MAP_BOUNDS"},
		{name: "center outside bounds", mutate: func(values map[string]string) { values["CARLINA_MAP_CENTER"] = "40,50.1" }, wantError: "MAP_CENTER"},
		{name: "min zoom nonfinite", mutate: func(values map[string]string) { values["CARLINA_MAP_MIN_ZOOM"] = "NaN" }, wantError: "MIN_ZOOM"},
		{name: "max zoom range", mutate: func(values map[string]string) { values["CARLINA_MAP_MAX_ZOOM"] = "23" }, wantError: "MAX_ZOOM"},
		{name: "zoom order", mutate: func(values map[string]string) {
			values["CARLINA_MAP_MIN_ZOOM"] = "10"
			values["CARLINA_MAP_MAX_ZOOM"] = "4"
		}, wantError: "MIN_ZOOM"},
		{name: "initial below minimum", mutate: func(values map[string]string) { values["CARLINA_MAP_MIN_ZOOM"] = "7" }, wantError: "INITIAL_ZOOM"},
		{name: "attribution missing", mutate: func(values map[string]string) { delete(values, "CARLINA_MAP_ATTRIBUTION") }, wantError: "ATTRIBUTION"},
		{name: "attribution control", mutate: func(values map[string]string) { values["CARLINA_MAP_ATTRIBUTION"] = "Open\nData" }, wantError: "ATTRIBUTION"},
		{name: "attribution markup", mutate: func(values map[string]string) { values["CARLINA_MAP_ATTRIBUTION"] = "<Open data>" }, wantError: "ATTRIBUTION"},
		{name: "attribution invalid UTF-8", mutate: func(values map[string]string) { values["CARLINA_MAP_ATTRIBUTION"] = string([]byte{'O', 0xff}) }, wantError: "ATTRIBUTION"},
		{name: "attribution environment quote", mutate: func(values map[string]string) { values["CARLINA_MAP_ATTRIBUTION"] = `Open "data"` }, wantError: "ATTRIBUTION"},
		{name: "attribution environment apostrophe", mutate: func(values map[string]string) { values["CARLINA_MAP_ATTRIBUTION"] = "Provider's data" }, wantError: "ATTRIBUTION"},
		{name: "attribution environment escape", mutate: func(values map[string]string) { values["CARLINA_MAP_ATTRIBUTION"] = `Open\\data` }, wantError: "ATTRIBUTION"},
		{name: "attribution byte order mark", mutate: func(values map[string]string) { values["CARLINA_MAP_ATTRIBUTION"] = "Open\ufeffdata" }, wantError: "ATTRIBUTION"},
		{name: "attribution noncharacter", mutate: func(values map[string]string) { values["CARLINA_MAP_ATTRIBUTION"] = "Open\ufdd0data" }, wantError: "ATTRIBUTION"},
		{name: "attribution nbsp", mutate: func(values map[string]string) { values["CARLINA_MAP_ATTRIBUTION"] = "Open\u00a0data" }, wantError: "ATTRIBUTION"},
		{name: "attribution figure space", mutate: func(values map[string]string) { values["CARLINA_MAP_ATTRIBUTION"] = "Open\u2007data" }, wantError: "ATTRIBUTION"},
		{name: "attribution narrow nbsp", mutate: func(values map[string]string) { values["CARLINA_MAP_ATTRIBUTION"] = "Open\u202fdata" }, wantError: "ATTRIBUTION"},
		{name: "attribution too long", mutate: func(values map[string]string) {
			values["CARLINA_MAP_ATTRIBUTION"] = strings.Repeat("x", MapAttributionLimit+1)
		}, wantError: "ATTRIBUTION"},
		{name: "attribution URL external", mutate: func(values map[string]string) { values["CARLINA_MAP_ATTRIBUTION_URL"] = "http://example.test/credits" }, wantError: "ATTRIBUTION_URL"},
		{name: "attribution URL credential", mutate: func(values map[string]string) {
			values["CARLINA_MAP_ATTRIBUTION_URL"] = "https://user:pass@example.test/credits"
		}, wantError: "ATTRIBUTION_URL", leak: "user:pass"},
		{name: "attribution URL relative", mutate: func(values map[string]string) { values["CARLINA_MAP_ATTRIBUTION_URL"] = "/credits" }, wantError: "ATTRIBUTION_URL"},
		{name: "attribution URL raw query space", mutate: func(values map[string]string) {
			values["CARLINA_MAP_ATTRIBUTION_URL"] = "https://example.test/credits?q=has space"
		}, wantError: "ATTRIBUTION_URL"},
		{name: "attribution URL environment quote", mutate: func(values map[string]string) {
			values["CARLINA_MAP_ATTRIBUTION_URL"] = "https://example.test/provider's-credits"
		}, wantError: "ATTRIBUTION_URL"},
		{name: "attribution URL byte order mark", mutate: func(values map[string]string) {
			values["CARLINA_MAP_ATTRIBUTION_URL"] = "https://example.test/\ufeffcredits"
		}, wantError: "ATTRIBUTION_URL"},
		{name: "attribution URL unicode host", mutate: func(values map[string]string) {
			values["CARLINA_MAP_ATTRIBUTION_URL"] = "https://mäps.example.test/credits"
		}, wantError: "ATTRIBUTION_URL"},
		{name: "attribution URL invalid IPv6", mutate: func(values map[string]string) {
			values["CARLINA_MAP_ATTRIBUTION_URL"] = "https://[2001:db8::zz]/credits"
		}, wantError: "ATTRIBUTION_URL"},
		{name: "attribution URL unicode whitespace", mutate: func(values map[string]string) {
			values["CARLINA_MAP_ATTRIBUTION_URL"] = "https://example.test/open\u00a0credits"
		}, wantError: "ATTRIBUTION_URL"},
		{name: "attribution URL too long", mutate: func(values map[string]string) {
			values["CARLINA_MAP_ATTRIBUTION_URL"] = "https://example.test/" + strings.Repeat("x", MapAttributionURLLimit)
		}, wantError: "ATTRIBUTION_URL"},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			values := openVectorMapValues()
			test.mutate(values)
			_, err := LoadWithLookup(mapLookup(values))
			if err == nil || !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("error = %v, want containing %q", err, test.wantError)
			}
			if test.leak != "" && strings.Contains(err.Error(), test.leak) {
				t.Fatalf("error leaked unsafe input %q: %v", test.leak, err)
			}
		})
	}
}

func TestOpenVectorMapConfigValidateRejectsWrongProfileBinding(t *testing.T) {
	t.Parallel()
	profile := openVectorMapValues()
	cfg, err := LoadWithLookup(mapLookup(profile))
	if err != nil {
		t.Fatal(err)
	}
	cfg.MapProfile = "disabled"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "MAP_OPEN_VECTOR") {
		t.Fatalf("Validate() error = %v, want profile binding error", err)
	}
}

func TestOpenVectorMapConfigAcceptsBracketedIPv6AttributionURL(t *testing.T) {
	t.Parallel()
	values := openVectorMapValues()
	values["CARLINA_MAP_ATTRIBUTION_URL"] = "https://[2001:db8::1]:8443/credits?x=1#map"
	if _, err := LoadWithLookup(mapLookup(values)); err != nil {
		t.Fatalf("LoadWithLookup(bracketed IPv6) = %v", err)
	}
}

func openVectorMapValues() map[string]string {
	return map[string]string{
		"CARLINA_MAP_PROFILE":         "open-vector",
		"CARLINA_MAP_STYLE_PATH":      "/maps/open/style.json",
		"CARLINA_MAP_ATTRIBUTION":     "Open data contributors",
		"CARLINA_MAP_ATTRIBUTION_URL": "https://example.test/credits",
		"CARLINA_MAP_CENTER":          "19.5,50.1",
		"CARLINA_MAP_INITIAL_ZOOM":    "6.5",
		"CARLINA_MAP_BOUNDS":          "14,48,25,55",
		"CARLINA_MAP_MIN_ZOOM":        "3",
		"CARLINA_MAP_MAX_ZOOM":        "18",
	}
}

func mustInt64(value string) int64 {
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		panic(err)
	}
	return parsed
}

func mapLookup(values map[string]string) LookupEnv {
	return func(name string) (string, bool) {
		value, ok := values[name]
		return value, ok
	}
}

func TestCookiesFollowThePublicAddress(t *testing.T) {
	t.Parallel()
	for address, secure := range map[string]bool{
		"":                            false,
		"http://gallery.home:8088":    false,
		"https://gallery.example.com": true,
		"HTTPS://gallery.example.com": true,
	} {
		cfg, err := LoadWithLookup(mapLookup(map[string]string{
			"CARLINA_ENVIRONMENT": "production", "CARLINA_DATABASE_URL": "postgresql://example.invalid/carlina",
			"CARLINA_BROWSER_UPLOAD_SPOOL_DIRECTORY": "/data/uploads", "CARLINA_PUBLIC_URL": address,
		}))
		if err != nil || cfg.AuthCookieSecure != secure {
			t.Errorf("%q: secure cookies %t, %v", address, cfg.AuthCookieSecure, err)
		}
	}
}
