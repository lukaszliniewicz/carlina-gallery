// Package api exposes Carlina Gallery's versioned HTTP API and web client.
package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/albums"
	"github.com/lukaszliniewicz/carlina-gallery/internal/analysis"
	"github.com/lukaszliniewicz/carlina-gallery/internal/buildinfo"
	"github.com/lukaszliniewicz/carlina-gallery/internal/capturedate"
	"github.com/lukaszliniewicz/carlina-gallery/internal/capturetime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/deliverytelemetry"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativecache"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/librarypreferences"
	"github.com/lukaszliniewicz/carlina-gallery/internal/locationauthority"
	"github.com/lukaszliniewicz/carlina-gallery/internal/managedpurge"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mapruntime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mediaruntime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudorigin"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photosurfacepreferences"
	"github.com/lukaszliniewicz/carlina-gallery/internal/places"
	"github.com/lukaszliniewicz/carlina-gallery/internal/preferences"
	"github.com/lukaszliniewicz/carlina-gallery/internal/readiness"
	"github.com/lukaszliniewicz/carlina-gallery/internal/retention"
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimeconfig"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/smartalbums"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
	"github.com/lukaszliniewicz/carlina-gallery/internal/upload"
)

// Dependencies contains the process services used by the HTTP handler.
type Dependencies struct {
	Analysis                  analysis.Service
	DirectAnalysis            analysis.DirectService
	Config                    config.Config
	Build                     buildinfo.Info
	Readiness                 readiness.Provider
	MapRuntime                MapRuntimeService
	MapRuntimeAdmin           MapRuntimeAdminService
	MapRuntimeValidation      MapRuntimeValidationService
	Places                    places.ViewportService
	PlacesFilmstrip           places.FilmstripService
	PlacesFilmstripPool       PlacesFilmstripTransactionPool
	PlacesFilmstripCatalog    PlacesFilmstripTimelineCatalog
	PlacesResults             places.ResultScopeService
	PlacesResultScopes        PlacesResultScopeResolver
	PlacesResultPool          PlacesResultTransactionPool
	PlacesResultCatalog       PlacesResultTimelineCatalog
	MapAccess                 places.AccessResolver
	Identity                  identity.Service
	Bootstrap                 identity.BootstrapService
	Admin                     identity.AdministrationService
	Onboarding                identity.OnboardingService
	Nextcloud                 nextcloud.Service
	NextcloudOrigins          NextcloudOriginAdminService
	NextcloudOriginValidation NextcloudOriginValidationService
	NextcloudOriginActivation NextcloudOriginActivationService
	Sources                   source.Service
	Gallery                   catalog.GalleryService
	SemanticSearch            search.QueryService
	SearchResults             search.ResultScopeService
	SearchResultScopes        SearchResultScopeResolver
	SearchResultPool          SearchResultTransactionPool
	SearchResultCatalog       SearchResultTimelineCatalog
	EmbeddingAdmin            search.AdministrationService
	RuntimeSettings           RuntimeSettingsService
	Uploads                   upload.Service
	CaptureTimezone           capturetime.Service
	CaptureDate               capturedate.Service
	LocationAuthority         locationauthority.Service
	CandidateBackfill         catalog.CandidateBackfillService
	DerivativePreparation     catalog.DerivativePreparationService
	BackgroundPregeneration   catalog.BackgroundPregenerationService
	ReviewPregeneration       catalog.ReviewPregenerationService
	Tags                      tags.Service
	Albums                    albums.Service
	SmartAlbums               smartalbums.Service
	Preferences               preferences.Service
	LibraryPreferences        librarypreferences.Service
	PhotoSurfacePreferences   photosurfacepreferences.Service
	Retention                 retention.Service
	DerivativePolicy          derivativepolicy.Service
	ManagedPurge              managedpurge.Service
	SourceMutation            sourcemutation.Service
	MediaRuntime              MediaRuntimeStatusService
	DeliveryTelemetry         *deliverytelemetry.Registry
	DerivativeCache           *derivativecache.Cache
	Logger                    *slog.Logger
	Now                       func() time.Time
}

// MapRuntimeService is the narrow public map-authority read used by the
// unauthenticated map configuration route. The API never receives private
// document, validation, generation, or network-observation fields.
type MapRuntimeService interface {
	CurrentPublic(context.Context) (mapruntime.PublicConfig, error)
}

// PlacesResultScopeResolver is the transaction-bound authorization half of a
// Places result. It remains separate from scope creation so the API can keep
// the scope lookup and catalog page in one PostgreSQL transaction.
type PlacesResultScopeResolver interface {
	ResolveTimelineScopeInTransaction(context.Context, pgx.Tx, places.ResultActor, string) (places.TimelineScope, error)
}

type PlacesResultTransactionPool interface {
	BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
}

type PlacesResultTimelineCatalog interface {
	TimelinePlacesResultInTransaction(context.Context, pgx.Tx, places.TimelineScope, catalog.TimelineOptions) (catalog.TimelinePage, error)
}

// PlacesFilmstripTransactionPool keeps current map-token revalidation, the
// private map member frontier, and catalog hydration in one snapshot.
type PlacesFilmstripTransactionPool interface {
	BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
}

// PlacesFilmstripTimelineCatalog performs ordinary safe Timeline hydration for
// an already-selected private Places frontier. It does not own map authority.
type PlacesFilmstripTimelineCatalog interface {
	FilmstripItemsInTransaction(context.Context, pgx.Tx, string, []places.FilmstripMember) ([]catalog.TimelineItem, error)
}

// SearchResultScopeResolver is the transaction-bound authorization half of a
// Search result. It remains separate from scope creation so the scope lookup
// and relevance page are performed in one PostgreSQL snapshot.
type SearchResultScopeResolver interface {
	ResolveResultTimelineScopeInTransaction(context.Context, pgx.Tx, search.ResultScopeActor, string) (search.ResultTimelineScope, error)
}

type SearchResultTransactionPool interface {
	BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
}

type SearchResultTimelineCatalog interface {
	SearchResultPageInTransaction(context.Context, pgx.Tx, catalog.SearchResultPageScope, string, int) (catalog.TimelinePage, error)
}

// New creates the complete API and static web handler.
func New(dependencies Dependencies) http.Handler {
	if dependencies.Logger == nil {
		dependencies.Logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	if dependencies.Now == nil {
		dependencies.Now = time.Now
	}
	if dependencies.MapAccess == nil && dependencies.Identity != nil {
		dependencies.MapAccess = dependencies.Identity
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/health/live", func(writer http.ResponseWriter, request *http.Request) {
		writeJSON(writer, http.StatusOK, map[string]any{
			"status":  "ok",
			"service": buildinfo.ServiceName,
			"time":    dependencies.Now().UTC(),
		})
	})
	mux.HandleFunc("GET /api/v1/health/ready", func(writer http.ResponseWriter, request *http.Request) {
		if dependencies.Readiness == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "readiness_unavailable", "readiness checker is not configured")
			return
		}
		report := dependencies.Readiness.Check(request.Context())
		status := http.StatusOK
		if !report.Ready() {
			status = http.StatusServiceUnavailable
		}
		writeJSON(writer, status, report)
	})
	mux.HandleFunc("GET /api/v1/version", func(writer http.ResponseWriter, _ *http.Request) {
		writeJSON(writer, http.StatusOK, dependencies.Build)
	})
	mux.HandleFunc("GET /api/v1/config/public", func(writer http.ResponseWriter, _ *http.Request) {
		writeJSON(writer, http.StatusOK, map[string]any{
			"product_name":                            config.ProductName,
			"environment":                             dependencies.Config.Environment,
			"authentication_enabled":                  dependencies.Identity != nil,
			"nextcloud_linking_enabled":               dependencies.Identity != nil && dependencies.Nextcloud != nil,
			"nextcloud_origin_settings_enabled":       dependencies.Identity != nil && dependencies.NextcloudOrigins != nil && dependencies.NextcloudOriginValidation != nil && dependencies.NextcloudOriginActivation != nil,
			"map_profile_settings_enabled":            dependencies.Identity != nil && dependencies.MapRuntimeAdmin != nil && dependencies.MapRuntimeValidation != nil,
			"source_management_enabled":               dependencies.Identity != nil && dependencies.Sources != nil,
			"gallery_enabled":                         dependencies.Identity != nil && dependencies.Gallery != nil,
			"search_results_enabled":                  dependencies.Identity != nil && dependencies.SearchResults != nil && dependencies.SearchResultScopes != nil && dependencies.SearchResultPool != nil && dependencies.SearchResultCatalog != nil,
			"runtime_settings_enabled":                dependencies.Identity != nil && dependencies.RuntimeSettings != nil,
			"browser_upload_enabled":                  dependencies.Identity != nil && dependencies.Uploads != nil,
			"capture_timezone_enabled":                dependencies.Identity != nil && dependencies.CaptureTimezone != nil,
			"capture_date_correction_enabled":         dependencies.Identity != nil && dependencies.CaptureDate != nil,
			"location_authority_enabled":              dependencies.Identity != nil && dependencies.LocationAuthority != nil,
			"capture_date_candidate_backfill_enabled": dependencies.Identity != nil && dependencies.CandidateBackfill != nil,
			"derivative_preparation_enabled":          dependencies.Identity != nil && dependencies.DerivativePreparation != nil,
			"taxonomy_tags_enabled":                   dependencies.Identity != nil && dependencies.Tags != nil,
			"albums_enabled":                          dependencies.Identity != nil && dependencies.Albums != nil,
			"smart_albums_enabled":                    dependencies.Identity != nil && smartAlbumItemsAvailable(dependencies.SmartAlbums),
			"album_covers_enabled":                    dependencies.Identity != nil && albumCoverProjectionAvailable(dependencies.Albums),
			"album_captions_enabled":                  dependencies.Identity != nil && albumCaptionAndCoverProjectionAvailable(dependencies.Albums),
			"album_reorder_enabled":                   dependencies.Identity != nil && dependencies.Albums != nil,
			"preferences_enabled":                     dependencies.Identity != nil && dependencies.Preferences != nil,
			"library_preferences_enabled":             dependencies.Identity != nil && dependencies.LibraryPreferences != nil,
			"retention_policy_enabled":                dependencies.Identity != nil && dependencies.Retention != nil,
			"managed_purge_enabled":                   dependencies.Identity != nil && dependencies.ManagedPurge != nil,
			"source_mutation_enabled":                 dependencies.Identity != nil && dependencies.SourceMutation != nil,
			"source_mutation_batches_enabled":         dependencies.Identity != nil && dependencies.SourceMutation != nil,
			"places_results_enabled":                  dependencies.Identity != nil && dependencies.Places != nil && dependencies.PlacesResults != nil && dependencies.PlacesResultScopes != nil && dependencies.PlacesResultPool != nil && dependencies.PlacesResultCatalog != nil,
			"trash_view_enabled":                      dependencies.Identity != nil && dependencies.SourceMutation != nil,
		})
	})
	registerIdentityRoutes(mux, dependencies)
	registerBootstrapRoutes(mux, dependencies)
	registerMembershipAdministrationRoutes(mux, dependencies)
	registerOnboardingRoutes(mux, dependencies)
	registerNextcloudRoutes(mux, dependencies)
	registerNextcloudOriginRoutes(mux, dependencies)
	registerMapRuntimeSettingsRoutes(mux, dependencies)
	registerSourceRoutes(mux, dependencies)
	registerSourceProcessingSelectionRoutes(mux, dependencies)
	registerSourceSelectionActivationRoutes(mux, dependencies)
	registerAnalysisProcessingEligibilityRoute(mux, dependencies)
	registerGalleryRoutes(mux, dependencies)
	registerSearchResultRoutes(mux, dependencies)
	registerSemanticSearchRoutes(mux, dependencies)
	registerRuntimeSettingsRoutes(mux, dependencies)
	registerUploadRoutes(mux, dependencies)
	registerCaptureTimezoneRoutes(mux, dependencies)
	registerCaptureDateCorrectionRoutes(mux, dependencies)
	registerLocationAuthorityRoutes(mux, dependencies)
	registerCandidateBackfillRoutes(mux, dependencies)
	registerDerivativePreparationRoutes(mux, dependencies)
	registerBackgroundPregenerationRoutes(mux, dependencies)
	registerReviewPregenerationRoutes(mux, dependencies)
	registerTaxonomyTagRoutes(mux, dependencies)
	registerAnalysisRoutes(mux, dependencies)
	registerGalleryAnalysisRoute(mux, dependencies)
	registerDirectAnalysisRoutes(mux, dependencies)
	registerAlbumRoutes(mux, dependencies)
	registerSmartAlbumRoutes(mux, dependencies)
	registerPreferenceRoutes(mux, dependencies)
	registerLibraryPreferenceRoutes(mux, dependencies)
	registerPhotoSurfacePreferenceRoutes(mux, dependencies)
	registerRetentionRoutes(mux, dependencies)
	registerDerivativePolicyRoutes(mux, dependencies)
	registerManagedPurgeRoutes(mux, dependencies)
	registerMediaRuntimeRoutes(mux, dependencies)
	registerDeliveryTelemetryRoutes(mux, dependencies)
	registerSourceMutationRoutes(mux, dependencies)
	registerPlacesResultRoutes(mux, dependencies)
	registerMapRoutes(mux, dependencies)
	mux.Handle("/", webHandler(dependencies.Config.WebDirectory))

	var handler http.Handler = mux
	handler = securityHeaders(handler)
	handler = accessLog(dependencies.Logger, handler)
	handler = recoverPanics(dependencies.Logger, handler)
	handler = requestIDs(handler)
	return handler
}

// MediaRuntimeStatusService is the deliberately narrow, safe browser-facing
// media-runtime contract. It keeps profile identities, digests, stack
// identities, and validation evidence behind the repository boundary.
type MediaRuntimeStatusService interface {
	Status(context.Context) (mediaruntime.Status, error)
}

// RuntimeSettingsService is the deliberately narrow browser-facing runtime
// settings contract. It prevents HTTP handlers from reaching raw revisions,
// documents, credential slots, or credential material in settings.
type RuntimeSettingsService interface {
	BrowserStatus(context.Context, string, string) (runtimeconfig.BrowserStatus, error)
	BrowserRevision(context.Context, string, string, string) (runtimeconfig.BrowserRevision, error)
	StageBrowserRuntimeInitial(context.Context, string, string, string, []byte, string) (runtimeconfig.BrowserRevision, error)
	StageBrowser(context.Context, string, string, runtimeconfig.BrowserStageInput, string) (runtimeconfig.BrowserRevision, error)
	ValidateBrowser(context.Context, string, string, string, string) (runtimeconfig.BrowserValidationResult, error)
	ActivateBrowser(context.Context, string, string, int64, string, int64, string, string) (runtimeconfig.BrowserActivationResult, error)
}

// NextcloudOriginAdminService is the narrow browser-facing administrator
// contract for schema 68's dormant origin authority. It deliberately exposes
// only the redacted status and audited local lifecycle commands; remote
// validation and runtime activation remain outside this API slice.
type NextcloudOriginAdminService interface {
	AdministratorStatus(context.Context, nextcloudorigin.Actor) (nextcloudorigin.AdministratorStatus, error)
	Stage(context.Context, nextcloudorigin.Actor, nextcloudorigin.ExpectedAuthority, nextcloudorigin.StageInput) (nextcloudorigin.AdministratorStatus, error)
	Pause(context.Context, nextcloudorigin.Actor, nextcloudorigin.ExpectedAuthority, nextcloudorigin.LifecycleInput) (nextcloudorigin.AdministratorStatus, error)
	Resume(context.Context, nextcloudorigin.Actor, nextcloudorigin.ExpectedAuthority, nextcloudorigin.LifecycleInput) (nextcloudorigin.AdministratorStatus, error)
	Retire(context.Context, nextcloudorigin.Actor, nextcloudorigin.ExpectedAuthority, nextcloudorigin.LifecycleInput) (nextcloudorigin.AdministratorStatus, error)
}

// NextcloudOriginValidationService is the narrow browser-facing contract for
// the temporary staged-origin Login Flow validation. It deliberately exposes
// no candidate transport, credentials, proof, or validation fact.
type NextcloudOriginValidationService interface {
	Start(context.Context, nextcloudorigin.Actor, nextcloudorigin.ExpectedAuthority, string) (nextcloud.OriginValidationStart, error)
	Poll(context.Context, nextcloudorigin.Actor, string, string, string) (nextcloud.OriginValidationPollResult, error)
	Cancel(context.Context, nextcloudorigin.Actor, string, string, string) error
}

// NextcloudOriginActivationService is the private administrator activation
// contract. The repository derives the successful validation fact itself;
// callers never submit a private validation identifier or proof.
type NextcloudOriginActivationService interface {
	Activate(context.Context, nextcloudorigin.Actor, nextcloudorigin.ExpectedAuthority, nextcloudorigin.ActivationInput) (nextcloudorigin.AdministratorStatus, error)
}

type contextKey string

const requestIDKey contextKey = "request-id"

func requestIDs(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requestID := newRequestID()
		writer.Header().Set("X-Request-ID", requestID)
		ctx := context.WithValue(request.Context(), requestIDKey, requestID)
		next.ServeHTTP(writer, request.WithContext(ctx))
	})
}

func newRequestID() string {
	buffer := make([]byte, 16)
	if _, err := rand.Read(buffer); err != nil {
		return "unavailable"
	}
	return hex.EncodeToString(buffer)
}

func requestID(request *http.Request) string {
	value, _ := request.Context().Value(requestIDKey).(string)
	return value
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		headers := writer.Header()
		// SvelteKit emits a hash-based resource policy in the static HTML. Keep
		// frame-ancestors in an HTTP header because browsers ignore it in a CSP
		// meta element. These independent policies are intentionally additive.
		headers.Set("Content-Security-Policy", "object-src 'none'; base-uri 'self'; frame-ancestors 'none'")
		headers.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		headers.Set("Referrer-Policy", "same-origin")
		headers.Set("X-Content-Type-Options", "nosniff")
		headers.Set("X-Frame-Options", "DENY")
		next.ServeHTTP(writer, request)
	})
}

func recoverPanics(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		defer func() {
			if recovered := recover(); recovered != nil {
				logger.Error("http handler panic", "request_id", requestID(request), "panic", recovered)
				writeError(writer, request, http.StatusInternalServerError, "internal_error", "the request could not be completed")
			}
		}()
		next.ServeHTTP(writer, request)
	})
}

type responseRecorder struct {
	http.ResponseWriter
	status int
}

func (recorder *responseRecorder) WriteHeader(status int) {
	if recorder.status != 0 {
		return
	}
	recorder.status = status
	recorder.ResponseWriter.WriteHeader(status)
}

func (recorder *responseRecorder) Write(body []byte) (int, error) {
	if recorder.status == 0 {
		recorder.WriteHeader(http.StatusOK)
	}
	return recorder.ResponseWriter.Write(body)
}

func (recorder *responseRecorder) Unwrap() http.ResponseWriter {
	return recorder.ResponseWriter
}

func accessLog(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		started := time.Now()
		recorder := &responseRecorder{ResponseWriter: writer}
		next.ServeHTTP(recorder, request)
		status := recorder.status
		if status == 0 {
			status = http.StatusOK
		}
		logger.Info("http request",
			"request_id", requestID(request),
			"method", request.Method,
			"path", request.URL.Path,
			"status", status,
			"duration_ms", time.Since(started).Milliseconds(),
		)
	})
}

func webHandler(directory string) http.Handler {
	root := os.DirFS(directory)
	server := http.FileServerFS(root)

	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if strings.HasPrefix(request.URL.Path, "/api/") {
			writeError(writer, request, http.StatusNotFound, "route_not_found", "API route not found")
			return
		}
		if request.Method != http.MethodGet && request.Method != http.MethodHead {
			writer.Header().Set("Allow", "GET, HEAD")
			writeError(writer, request, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
			return
		}
		if request.URL.Path == "/setup" && request.URL.RawQuery != "" {
			noStore(writer)
			writeError(writer, request, http.StatusBadRequest, "clean_setup_url_required", "setup must be opened without a query string")
			return
		}

		requestedPath := strings.TrimPrefix(path.Clean("/"+request.URL.Path), "/")
		if requestedPath == "" || requestedPath == "." {
			requestedPath = "index.html"
		}
		if info, err := fs.Stat(root, requestedPath); err == nil && !info.IsDir() {
			setStaticCacheHeader(writer, requestedPath)
			server.ServeHTTP(writer, request)
			return
		}

		if _, err := fs.Stat(root, "index.html"); err != nil {
			writeError(writer, request, http.StatusNotFound, "web_client_unavailable", "web client has not been built")
			return
		}

		writer.Header().Set("Cache-Control", "no-cache")
		requestCopy := request.Clone(request.Context())
		urlCopy := cloneURL(request.URL)
		urlCopy.Path = "/"
		requestCopy.URL = urlCopy
		server.ServeHTTP(writer, requestCopy)
	})
}

func cloneURL(source *url.URL) *url.URL {
	copy := *source
	return &copy
}

func setStaticCacheHeader(writer http.ResponseWriter, requestedPath string) {
	if strings.HasPrefix(requestedPath, "_app/immutable/") {
		writer.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		return
	}
	writer.Header().Set("Cache-Control", "no-cache")
}

func writeJSON(writer http.ResponseWriter, status int, payload any) {
	writer.Header().Set("Content-Type", "application/json; charset=utf-8")
	writer.WriteHeader(status)
	if err := json.NewEncoder(writer).Encode(payload); err != nil {
		return
	}
}

func writeError(writer http.ResponseWriter, request *http.Request, status int, code, message string) {
	writeJSON(writer, status, map[string]any{
		"error": map[string]string{
			"code":       code,
			"message":    message,
			"request_id": requestID(request),
		},
	})
}
