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
	"runtime/debug"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/buildinfo"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/managedpurge"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/readiness"
	"github.com/lukaszliniewicz/carlina-gallery/internal/retention"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
	"github.com/lukaszliniewicz/carlina-gallery/internal/upload"
)

// Dependencies contains the process services used by the HTTP handler.
type Dependencies struct {
	Config             config.Config
	Readiness          readiness.Provider
	Settings           SettingRecords
	MapSettings        MapSettings
	Identity           identity.Service
	FirstAdministrator FirstAdministratorService
	Admin              identity.AdministrationService
	TimeZones          identity.TimeZoneService
	Photos             PhotoLists
	Onboarding         identity.OnboardingService
	Nextcloud          nextcloud.Service
	NextcloudSettings  NextcloudSettings
	ChangeHook         ChangeHook
	ImportSettings     ImportSettings
	PreviewSettings    PreviewSettings
	PreviewSamples     PreviewSamples
	FaceSettings       FaceSettings
	Sources            source.Service
	Gallery            catalog.GalleryService
	LibrarySearch      LibrarySearch
	AISettings         AISettings
	SecondLook         SecondLook
	Consents           Consents
	Uploads            upload.Service
	Tags               tags.Service
	Albums             Albums
	People             People
	PhotoChanges       PhotoChanges
	Queue              Queue
	ChangeLog          ChangeLog
	Retention          retention.Service
	ManagedPurge       managedpurge.Service
	// Version is that of the gallery, for programs.
	Version string
	Logger  *slog.Logger
	Now     func() time.Time
}

// New creates the complete API and static web handler.
func New(dependencies Dependencies) http.Handler {
	if dependencies.Logger == nil {
		dependencies.Logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	dependencies.Logger = slog.New(errorFilter{dependencies.Logger.Handler()})
	if dependencies.Now == nil {
		dependencies.Now = time.Now
	}

	var handler http.Handler = register(dependencies).mux
	handler = securityHeaders(handler)
	handler = accessLog(dependencies.Logger, handler)
	handler = recoverPanics(dependencies.Logger, handler)
	handler = requestIDs(handler)
	return handler
}

func register(dependencies Dependencies) *routes {
	mux := &routes{mux: http.NewServeMux(), dependencies: dependencies}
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
	mux.HandleFunc("GET /api/v1/config/public", func(writer http.ResponseWriter, request *http.Request) {
		writeJSON(writer, http.StatusOK, map[string]any{
			"nextcloud_linking_enabled": nextcloudEnabled(request, dependencies),
			"source_management_enabled": dependencies.Identity != nil && dependencies.Sources != nil,
			"search_results_enabled":    dependencies.Identity != nil && dependencies.LibrarySearch != nil,
			"browser_upload_enabled":    dependencies.Identity != nil && dependencies.Uploads != nil,
			"taxonomy_tags_enabled":     dependencies.Identity != nil && dependencies.Tags != nil,
			"people":                    facesEnabled(request, dependencies),
			"manage_files":              managesFiles(request, dependencies),
		})
	})
	registerIdentityRoutes(mux, dependencies)
	registerAccountRoutes(mux, dependencies)
	registerProgramRoutes(mux, dependencies)
	registerSetupRoutes(mux, dependencies)
	registerMembershipAdministrationRoutes(mux, dependencies)
	registerLibraryRoutes(mux, dependencies)
	registerOnboardingRoutes(mux, dependencies)
	registerNextcloudRoutes(mux, dependencies)
	registerNextcloudSettingsRoutes(mux, dependencies)
	registerChangeHookRoutes(mux, dependencies)
	registerImportSettingsRoutes(mux, dependencies)
	registerComputerRoute(mux, dependencies)
	registerSourceRoutes(mux, dependencies)
	registerNextcloudFolderRoutes(mux, dependencies)
	registerDiskCopyRoutes(mux, dependencies)
	registerFolderRoutes(mux, dependencies)
	registerSourceProcessingSelectionRoutes(mux, dependencies)
	registerSourceSelectionActivationRoutes(mux, dependencies)
	registerGalleryRoutes(mux, dependencies)
	registerPreviewRoutes(mux, dependencies)
	registerPreviewSampleRoutes(mux, dependencies)
	registerFaceRoutes(mux, dependencies)
	registerPeopleRoutes(mux, dependencies)
	registerLibrarySearchRoutes(mux, dependencies)
	registerAISettingsRoutes(mux, dependencies)
	registerConsentRoutes(mux, dependencies)
	registerUploadRoutes(mux, dependencies)
	registerTimeZoneRoutes(mux, dependencies)
	registerPhotoRoutes(mux, dependencies)
	registerSecondLookRoutes(mux, dependencies)
	registerTaxonomyRoutes(mux, dependencies)
	registerAlbumRoutes(mux, dependencies)
	registerQueueRoutes(mux, dependencies)
	registerQueueWorkRoutes(mux, dependencies)
	registerChangeRoutes(mux, dependencies)
	registerRetentionRoutes(mux, dependencies)
	registerManagedPurgeRoutes(mux, dependencies)
	registerMapRoutes(mux, dependencies)
	registerMCPRoute(mux, dependencies)
	mux.HandleFunc("/", webHandler(dependencies))
	return mux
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

const contentSecurityPolicy = "object-src 'none'; base-uri 'self'; frame-ancestors 'none'"

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		headers := writer.Header()
		// SvelteKit emits a hash-based resource policy in the static HTML. Keep
		// frame-ancestors in an HTTP header because browsers ignore it in a CSP
		// meta element. These independent policies are intentionally additive.
		headers.Set("Content-Security-Policy", contentSecurityPolicy)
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
			if recovered := recover(); recovered == http.ErrAbortHandler {
				panic(recovered) // the server closes the connection
			} else if recovered != nil {
				logger.Error("http handler panic", "request_id", requestID(request), "panic", recovered,
					"stack", string(debug.Stack()))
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

func webHandler(dependencies Dependencies) http.HandlerFunc {
	root := os.DirFS(dependencies.Config.WebDirectory)
	server := http.FileServerFS(root)

	return func(writer http.ResponseWriter, request *http.Request) {
		// Programs look in "/.well-known/" for another way to sign in. The gallery has none.
		if strings.HasPrefix(request.URL.Path, "/api/") || strings.Contains(request.URL.Path, "/.well-known/") {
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

		if !strings.HasPrefix(request.URL.Path, "/_app/immutable/") {
			allowMapServer(writer, request, dependencies)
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
	}
}

// allowMapServer lets the page, and the map's worker script, load data from this
// server and from the chosen map server only.
func allowMapServer(writer http.ResponseWriter, request *http.Request, dependencies Dependencies) {
	sources := "'self'"
	if dependencies.MapSettings != nil {
		chosen, err := dependencies.MapSettings.Map(request.Context())
		if err != nil {
			dependencies.Logger.Error("map settings", "request_id", requestID(request), "error", err)
		} else if origin := chosen.Origin(); origin != "" {
			sources += " " + origin
		}
	}
	writer.Header().Set("Content-Security-Policy", contentSecurityPolicy+"; connect-src "+sources)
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
