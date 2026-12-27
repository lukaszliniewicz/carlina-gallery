package api

import (
	"errors"
	"net/http"

	"github.com/lukaszliniewicz/carlina-gallery/internal/mediaruntime"
)

// mediaRuntimeStatusResponse is an explicit browser DTO. Do not encode
// mediaruntime.Status directly: its package-level type is also used by worker
// and activation code, while this response must remain a closed safe
// projection.
type mediaRuntimeStatusResponse struct {
	State                string                            `json:"state"`
	ActivationGeneration int64                             `json:"activation_generation,omitempty"`
	ValidationContract   string                            `json:"validation_contract,omitempty"`
	Limits               *mediaRuntimeLimitsResponse       `json:"limits,omitempty"`
	Capabilities         *mediaRuntimeCapabilitiesResponse `json:"capabilities,omitempty"`
	RestartRequired      bool                              `json:"restart_required"`
}

type mediaRuntimeLimitsResponse struct {
	MaximumInspectionSourceBytes int64 `json:"maximum_inspection_source_bytes"`
	MaximumSourcePixels          int64 `json:"maximum_source_pixels"`
	MaximumSourceDimension       int   `json:"maximum_source_dimension"`
	MaximumDerivativeBytes       int64 `json:"maximum_derivative_bytes"`
	MaximumDecodeBytes           int64 `json:"maximum_decode_bytes"`
	MaximumActiveMediaJobs       int   `json:"maximum_active_media_jobs"`
	MaximumNativeThreadsPerJob   int   `json:"maximum_native_threads_per_job"`
}

type mediaRuntimeCapabilitiesResponse struct {
	ReleaseSuiteSuccess bool `json:"release_suite_success"`
	JPEGQualified       bool `json:"jpeg_qualified"`
	WebPQualified       bool `json:"webp_qualified"`
	AVIFQualified       bool `json:"avif_qualified"`
	JPEGXLQualified     bool `json:"jpeg_xl_qualified"`
	ICCQualified        bool `json:"icc_qualified"`
	RAWQualified        bool `json:"raw_qualified"`
}

func registerMediaRuntimeRoutes(mux *http.ServeMux, dependencies Dependencies) {
	// Register without a method in order to apply no-store to the method
	// rejection response as well. The route remains read-only and has no CSRF
	// requirement.
	mux.HandleFunc("/api/v1/admin/settings/media-runtime", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.Method != http.MethodGet {
			writer.Header().Set("Allow", http.MethodGet)
			writeError(writer, request, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
			return
		}
		if _, ok := requireAdministrator(writer, request, dependencies); !ok {
			return
		}
		if dependencies.MediaRuntime == nil {
			writeMediaRuntimeUnavailable(writer, request)
			return
		}
		status, err := dependencies.MediaRuntime.Status(request.Context())
		if err != nil {
			writeMediaRuntimeServiceError(writer, request, dependencies, err)
			return
		}
		writeJSON(writer, http.StatusOK, projectMediaRuntimeStatus(status))
	})
}

func projectMediaRuntimeStatus(status mediaruntime.Status) mediaRuntimeStatusResponse {
	projection := mediaRuntimeStatusResponse{State: status.State, RestartRequired: status.RestartRequired}
	if status.State != "active" || status.Limits == nil || status.Capabilities == nil {
		return projection
	}
	limits := &mediaRuntimeLimitsResponse{
		MaximumInspectionSourceBytes: status.Limits.MaximumInspectionSourceBytes,
		MaximumSourcePixels:          status.Limits.MaximumSourcePixels,
		MaximumSourceDimension:       status.Limits.MaximumSourceDimension,
		MaximumDerivativeBytes:       status.Limits.MaximumDerivativeBytes,
		MaximumDecodeBytes:           status.Limits.MaximumDecodeBytes,
		MaximumActiveMediaJobs:       status.Limits.MaximumActiveMediaJobs,
		MaximumNativeThreadsPerJob:   status.Limits.MaximumNativeThreadsPerJob,
	}
	capabilities := &mediaRuntimeCapabilitiesResponse{
		ReleaseSuiteSuccess: status.Capabilities.ReleaseSuiteSuccess,
		JPEGQualified:       status.Capabilities.JPEGQualified,
		WebPQualified:       status.Capabilities.WebPQualified,
		AVIFQualified:       status.Capabilities.AVIFQualified,
		JPEGXLQualified:     status.Capabilities.JPEGXLQualified,
		ICCQualified:        status.Capabilities.ICCQualified,
		RAWQualified:        status.Capabilities.RAWQualified,
	}
	projection.ActivationGeneration = status.ActivationGeneration
	projection.ValidationContract = status.ValidationContract
	projection.Limits = limits
	projection.Capabilities = capabilities
	return projection
}

func writeMediaRuntimeUnavailable(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusServiceUnavailable, "media_runtime_unavailable", "media runtime status is unavailable")
}

func writeMediaRuntimeServiceError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, err error) {
	if errors.Is(err, mediaruntime.ErrUnavailable) {
		writeMediaRuntimeUnavailable(writer, request)
		return
	}
	if dependencies.Logger != nil {
		dependencies.Logger.Error("read media runtime status", "request_id", requestID(request), "error_class", "service_failure")
	}
	writeError(writer, request, http.StatusInternalServerError, "media_runtime_failed", "media runtime status could not be read")
}
