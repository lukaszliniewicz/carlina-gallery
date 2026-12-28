// Package observability provides optional process-local, closed-label metrics.
package observability

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Stage identifies a fixed processing boundary. Unknown values become other.
type Stage string

const (
	StartupRuntime     Stage = "startup_runtime"
	StartupTools       Stage = "startup_tools"
	JobClaim           Stage = "job_claim"
	InputHold          Stage = "input_hold"
	SourceStage        Stage = "source_stage"
	SourceCommit       Stage = "source_commit"
	InputReclaim       Stage = "input_reclaim"
	SourceFetchHeaders Stage = "source_fetch_headers"
	DAVList            Stage = "dav_list"
	DAVRead            Stage = "dav_read"
	MediaAdmission     Stage = "media_admission"
	MediaInspect       Stage = "media_inspect"
	MediaRender        Stage = "media_render"
	MediaFaces         Stage = "media_faces"
	MediaFaceVectors   Stage = "media_face_vectors"
	MediaStage         Stage = "media_stage"
	MediaCommit        Stage = "media_commit"
	MediaPublish       Stage = "media_publish"
	NativeCommand      Stage = "native_command"
	DatabaseQuery      Stage = "database_query"
	DatabaseAcquire    Stage = "database_acquire"
)

// Outcome describes a durable or operational completion without error text.
type Outcome string

const (
	OK        Outcome = "ok"
	Failed    Outcome = "failed"
	Cancelled Outcome = "cancelled"
	Deferred  Outcome = "deferred"
)

var buckets = []float64{.001, .005, .02, .1, .5, 1, 2, 5, 10, 30, 120, 300}

type registryKey struct{}
type stageKey struct{}

// Registry owns its collectors; it never uses the global Prometheus registry.
type Registry struct {
	gatherer       *prometheus.Registry
	registerer     prometheus.Registerer
	duration       *prometheus.HistogramVec
	inflight       *prometheus.GaugeVec
	bytes          *prometheus.CounterVec
	nativeDuration *prometheus.HistogramVec
	nativeCPU      *prometheus.CounterVec
	jobDuration    *prometheus.HistogramVec
	jobInflight    *prometheus.GaugeVec
	eligibility    *prometheus.HistogramVec
	diskOriginals  *prometheus.CounterVec
}

// New creates an isolated registry for one supported process role.
func New(role string) (*Registry, error) {
	switch role {
	case "api", "source", "media", "embedding":
	default:
		return nil, fmt.Errorf("invalid observability role")
	}
	r := &Registry{gatherer: prometheus.NewRegistry()}
	r.registerer = prometheus.WrapRegistererWith(prometheus.Labels{"role": role}, r.gatherer)
	r.duration = prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "carlina_stage_duration_seconds", Help: "Stage completion duration.", Buckets: buckets}, []string{"stage", "outcome"})
	r.inflight = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "carlina_stage_inflight", Help: "Currently executing stages."}, []string{"stage"})
	r.bytes = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "carlina_stage_bytes_total", Help: "Bytes processed by stage."}, []string{"stage"})
	r.nativeDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "carlina_native_duration_seconds", Help: "Native command wall duration by enclosing stage.", Buckets: buckets}, []string{"stage", "outcome"})
	r.nativeCPU = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "carlina_native_cpu_seconds_total", Help: "Native command CPU time by enclosing stage."}, []string{"stage", "mode"})
	r.jobDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "carlina_job_duration_seconds", Help: "Job execution duration.", Buckets: buckets}, []string{"kind", "outcome"})
	r.jobInflight = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "carlina_job_inflight", Help: "Currently executing jobs."}, []string{"kind"})
	r.eligibility = prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "carlina_job_eligibility_wait_seconds", Help: "Time since a claimed job became eligible.", Buckets: buckets}, []string{"kind"})
	r.diskOriginals = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "carlina_source_disk_originals_total", Help: "Originals of Nextcloud sources with a disk copy, by where they came from."}, []string{"result"})
	for _, collector := range []prometheus.Collector{collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{})} {
		if err := prometheus.WrapRegistererWithPrefix("carlina_", r.registerer).Register(collector); err != nil {
			return nil, fmt.Errorf("register observability collector")
		}
	}
	for _, collector := range []prometheus.Collector{r.duration, r.inflight, r.bytes, r.nativeDuration, r.nativeCPU, r.jobDuration, r.jobInflight, r.eligibility, r.diskOriginals} {
		if err := r.registerer.Register(collector); err != nil {
			return nil, fmt.Errorf("register observability collector")
		}
	}
	return r, nil
}

// WithRegistry carries an optional registry without replacing cancellation or values.
func WithRegistry(ctx context.Context, r *Registry) context.Context {
	if ctx == nil || r == nil {
		return ctx
	}
	return context.WithValue(ctx, registryKey{}, r)
}

// FromContext returns the closest registry, or nil when observation is disabled.
func FromContext(ctx context.Context) *Registry {
	if ctx == nil {
		return nil
	}
	r, _ := ctx.Value(registryKey{}).(*Registry)
	return r
}
func stageLabel(stage Stage) string {
	switch stage {
	case StartupRuntime, StartupTools, JobClaim, InputHold, SourceStage, SourceCommit, InputReclaim, SourceFetchHeaders, DAVList, DAVRead, MediaAdmission, MediaInspect, MediaRender, MediaFaces, MediaFaceVectors, MediaStage, MediaCommit, MediaPublish, NativeCommand, DatabaseQuery, DatabaseAcquire:
		return string(stage)
	}
	return "other"
}
func outcomeLabel(outcome Outcome) string {
	switch outcome {
	case OK, Failed, Cancelled, Deferred:
		return string(outcome)
	}
	return "other"
}
func kindLabel(kind string) string {
	switch kind {
	case "media.inspect":
		return "inspect"
	case "media.preview", "media.deep_zoom_pyramid", "media.deep_zoom_reclaim":
		return "preview"
	case "media.faces", "media.people", "media.face_mark":
		return "faces"
	case "source.materialize":
		return "materialize"
	case "source.input":
		return "source_input"
	default:
		return "other"
	}
}

// OutcomeForError classifies errors without storing their text.
func OutcomeForError(err error) Outcome {
	if err == nil {
		return OK
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return Cancelled
	}
	return Failed
}
func seconds(duration time.Duration) float64 {
	if duration < 0 {
		return 0
	}
	return duration.Seconds()
}

// DiskOriginalResult says where an original of a Nextcloud source with a disk
// copy was read from. Unknown values become other.
type DiskOriginalResult string

const (
	DiskOriginalOnDisk    DiskOriginalResult = "disk"
	DiskOriginalDifferent DiskOriginalResult = "different"
	DiskOriginalMissing   DiskOriginalResult = "missing"
)

func diskOriginalLabel(result DiskOriginalResult) string {
	switch result {
	case DiskOriginalOnDisk, DiskOriginalDifferent, DiskOriginalMissing:
		return string(result)
	}
	return "other"
}

// ObserveDiskOriginal counts an original of a Nextcloud source that has a disk
// copy, without its path or identity.
func ObserveDiskOriginal(ctx context.Context, result DiskOriginalResult) {
	if r := FromContext(ctx); r != nil {
		r.diskOriginals.WithLabelValues(diskOriginalLabel(result)).Inc()
	}
}

// Start observes one stage; its concurrent-safe completion function acts once.
func Start(ctx context.Context, stage Stage) (context.Context, func(Outcome)) {
	r := FromContext(ctx)
	if r == nil {
		return ctx, func(Outcome) {}
	}
	label := stageLabel(stage)
	start := time.Now()
	r.inflight.WithLabelValues(label).Inc()
	var once sync.Once
	return context.WithValue(ctx, stageKey{}, Stage(label)), func(outcome Outcome) {
		once.Do(func() {
			r.inflight.WithLabelValues(label).Dec()
			r.duration.WithLabelValues(label, outcomeLabel(outcome)).Observe(time.Since(start).Seconds())
		})
	}
}

// ObserveDuration records a completed interval without changing its context.
func ObserveDuration(ctx context.Context, stage Stage, duration time.Duration, outcome Outcome) {
	if r := FromContext(ctx); r != nil {
		r.duration.WithLabelValues(stageLabel(stage), outcomeLabel(outcome)).Observe(seconds(duration))
	}
}

// AddBytes counts positive processed bytes using a fixed stage label.
func AddBytes(ctx context.Context, stage Stage, n int64) {
	if r := FromContext(ctx); r != nil && n > 0 {
		r.bytes.WithLabelValues(stageLabel(stage)).Add(float64(n))
	}
}

// ObserveNative records child wall and CPU time against the enclosing stage.
func ObserveNative(ctx context.Context, wall, user, system time.Duration, err error) {
	if r := FromContext(ctx); r != nil {
		stage, _ := ctx.Value(stageKey{}).(Stage)
		label := stageLabel(stage)
		r.nativeDuration.WithLabelValues(label, outcomeLabel(OutcomeForError(err))).Observe(seconds(wall))
		r.nativeCPU.WithLabelValues(label, "user").Add(seconds(user))
		r.nativeCPU.WithLabelValues(label, "system").Add(seconds(system))
	}
}

// Job records execution and eligibility wait, never creation or first-start age.
func Job(ctx context.Context, kind string, eligibleAt time.Time) (context.Context, func(Outcome)) {
	r := FromContext(ctx)
	if r == nil {
		return ctx, func(Outcome) {}
	}
	label := kindLabel(kind)
	start := time.Now()
	wait := time.Duration(0)
	if !eligibleAt.IsZero() {
		wait = start.Sub(eligibleAt)
	}
	r.eligibility.WithLabelValues(label).Observe(seconds(wait))
	r.jobInflight.WithLabelValues(label).Inc()
	var once sync.Once
	return ctx, func(outcome Outcome) {
		once.Do(func() {
			r.jobInflight.WithLabelValues(label).Dec()
			r.jobDuration.WithLabelValues(label, outcomeLabel(outcome)).Observe(time.Since(start).Seconds())
		})
	}
}

// Handler serves bounded, uncached GET scrapes from this registry only.
func (r *Registry) Handler() http.Handler {
	if r == nil {
		return http.NotFoundHandler()
	}
	handler := promhttp.HandlerFor(r.gatherer, promhttp.HandlerOpts{MaxRequestsInFlight: 2, Timeout: 2 * time.Second})
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if req.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if req.URL.RawQuery != "" {
			http.Error(w, "invalid metrics query", http.StatusBadRequest)
			return
		}
		handler.ServeHTTP(w, req)
	})
}
