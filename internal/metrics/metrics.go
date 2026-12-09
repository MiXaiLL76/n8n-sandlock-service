// Package metrics provides the Prometheus instrumentation of the API and of
// the runner. The two recorders share one registry, so one /metrics serves
// both. NewAPIRecorder(false) returns a recorder whose observation methods are
// no-ops and whose Registry is nil.
package metrics

import (
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// Namespace is the prefix applied to every metric this package emits.
const Namespace = "sandbox"

// Role label values distinguish metrics emitted by the API vs the runner.
const (
	RoleAPI    = "api"
	RoleRunner = "runner"
)

// Operation label values used with ObserveSandboxOp / ObserveContainerOp.
const (
	OpCreate        = "create"
	OpDelete        = "delete"
	OpStop          = "stop"
	OpEnsureRunning = "ensure_running"
	// OpRecover is the wake of a sandbox whose daemon ended by itself. Kept
	// apart from ensure_running, the wake after an idle stop.
	OpRecover = "recover"
)

// Limit label values used with ObserveRequestLimited.
const (
	// LimitTenant is the API's per-tenant cap.
	LimitTenant = "tenant"
	// LimitSandbox is the runner's per-sandbox cap.
	LimitSandbox = "sandbox"
)

// Handler returns the http.Handler that serves the registry's metrics in
// Prometheus exposition format.
func Handler(reg *prometheus.Registry) http.Handler {
	return promhttp.HandlerFor(reg, promhttp.HandlerOpts{Registry: reg})
}

// newRegistry constructs a registry pre-loaded with the standard Go runtime
// and process collectors.
func newRegistry() *prometheus.Registry {
	reg := prometheus.NewRegistry()
	reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	return reg
}

// buildHTTPMetrics registers the shared HTTP request counter / latency
// histogram pair for the given role and returns them.
func buildHTTPMetrics(reg *prometheus.Registry, role string) (*prometheus.CounterVec, *prometheus.HistogramVec) {
	requests := prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace:   Namespace,
			Name:        "http_requests_total",
			Help:        "Total HTTP requests handled, labeled by route pattern, method, and status code.",
			ConstLabels: prometheus.Labels{"role": role},
		},
		[]string{"route", "method", "status"},
	)
	duration := prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace:   Namespace,
			Name:        "http_request_duration_seconds",
			Help:        "Duration of HTTP requests in seconds, labeled by route pattern and method.",
			Buckets:     prometheus.DefBuckets,
			ConstLabels: prometheus.Labels{"role": role},
		},
		[]string{"route", "method"},
	)
	reg.MustRegister(requests, duration)
	return requests, duration
}

// buildLimitMetrics registers the counter of requests a concurrency limit
// turned away. http_requests_total cannot tell which limit refused a 429: the
// API passes the per-sandbox 429 of the runner through unchanged.
func buildLimitMetrics(reg *prometheus.Registry, role string) *prometheus.CounterVec {
	limited := prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace:   Namespace,
			Name:        "http_requests_limited_total",
			Help:        "HTTP requests turned away by a concurrency limit, labeled by the limit that refused them.",
			ConstLabels: prometheus.Labels{"role": role},
		},
		[]string{"limit"},
	)
	reg.MustRegister(limited)
	return limited
}

// buildInflightGauge registers the gauge of HTTP requests in progress, which
// HTTPMiddleware moves.
func buildInflightGauge(reg *prometheus.Registry, role string) prometheus.Gauge {
	inflight := prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace:   Namespace,
		Name:        "http_requests_in_flight",
		Help:        "HTTP requests in progress.",
		ConstLabels: prometheus.Labels{"role": role},
	})
	reg.MustRegister(inflight)
	return inflight
}

// APIRecorder owns the metric instruments of the API.
//
// A recorder built with NewAPIRecorder(false) is a no-op: every observation
// method returns immediately and Registry() returns nil.
type APIRecorder struct {
	reg          *prometheus.Registry
	httpRequests *prometheus.CounterVec
	httpDuration *prometheus.HistogramVec
	httpInflight prometheus.Gauge
	httpLimited  *prometheus.CounterVec
	sandboxOps   *prometheus.CounterVec
}

// NewAPIRecorder builds the API recorder. If enabled is false, the returned
// recorder discards all observations and exposes a nil Registry.
func NewAPIRecorder(enabled bool) *APIRecorder {
	if !enabled {
		return &APIRecorder{}
	}
	reg := newRegistry()
	httpReq, httpDur := buildHTTPMetrics(reg, RoleAPI)
	sandboxOps := prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace:   Namespace,
			Name:        "sandbox_operations_total",
			Help:        "Sandbox lifecycle operations performed by the API, labeled by operation and result.",
			ConstLabels: prometheus.Labels{"role": RoleAPI},
		},
		[]string{"operation", "result"},
	)
	reg.MustRegister(sandboxOps)
	return &APIRecorder{
		reg:          reg,
		httpRequests: httpReq,
		httpDuration: httpDur,
		httpInflight: buildInflightGauge(reg, RoleAPI),
		httpLimited:  buildLimitMetrics(reg, RoleAPI),
		sandboxOps:   sandboxOps,
	}
}

// Registry returns the underlying Prometheus registry, or nil if disabled.
func (r *APIRecorder) Registry() *prometheus.Registry { return r.reg }

// Enabled reports whether metrics observations are active.
func (r *APIRecorder) Enabled() bool { return r.reg != nil }

// ObserveHTTP records a finished HTTP request.
func (r *APIRecorder) ObserveHTTP(route, method string, status int, dur time.Duration) {
	if r.reg == nil {
		return
	}
	r.httpRequests.WithLabelValues(route, method, strconv.Itoa(status)).Inc()
	r.httpDuration.WithLabelValues(route, method).Observe(dur.Seconds())
}

// AddHTTPInFlight moves the gauge of HTTP requests in progress by delta.
func (r *APIRecorder) AddHTTPInFlight(delta float64) {
	if r.reg == nil {
		return
	}
	r.httpInflight.Add(delta)
}

// ObserveSandboxOp records a sandbox lifecycle operation result.
func (r *APIRecorder) ObserveSandboxOp(operation string, success bool) {
	if r.reg == nil {
		return
	}
	r.sandboxOps.WithLabelValues(operation, resultLabel(success)).Inc()
}

// SandboxOpCount returns the counter value for a sandbox operation with the
// given result. Intended for tests in other packages.
func (r *APIRecorder) SandboxOpCount(operation string, success bool) float64 {
	if r.reg == nil {
		return 0
	}
	return testutil.ToFloat64(r.sandboxOps.WithLabelValues(operation, resultLabel(success)))
}

// ObserveRequestLimited records a request turned away by the given limit
// (LimitTenant).
func (r *APIRecorder) ObserveRequestLimited(limit string) {
	if r.reg == nil {
		return
	}
	r.httpLimited.WithLabelValues(limit).Inc()
}

// RequestsLimitedCount returns the counter value for requests turned away by
// the given limit. Intended for tests in other packages.
func (r *APIRecorder) RequestsLimitedCount(limit string) float64 {
	if r.reg == nil {
		return 0
	}
	return testutil.ToFloat64(r.httpLimited.WithLabelValues(limit))
}

// SetActiveSandboxes registers a scrape-time gauge that calls f to read the
// current sandbox count. Safe to call exactly once per recorder.
func (r *APIRecorder) SetActiveSandboxes(f func() float64) {
	if r.reg == nil {
		return
	}
	r.reg.MustRegister(prometheus.NewGaugeFunc(
		prometheus.GaugeOpts{
			Namespace:   Namespace,
			Name:        "sandboxes_active",
			Help:        "Current number of sandboxes tracked by the API store.",
			ConstLabels: prometheus.Labels{"role": RoleAPI},
		},
		f,
	))
}

// containerOpBuckets sizes the latency histogram of the runner operations. A
// create copies the home template, so the upper bound is 120 s. A wake takes
// less than a second, so the lower buckets are small.
var containerOpBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 30, 60, 120}

// RunnerRecorder owns the metric instruments of the runner.
type RunnerRecorder struct {
	// reg is the registry of the API recorder, or nil when metrics are off.
	reg                 *prometheus.Registry
	httpRequests        *prometheus.CounterVec
	httpDuration        *prometheus.HistogramVec
	httpInflight        prometheus.Gauge
	httpLimited         *prometheus.CounterVec
	containerOps        *prometheus.CounterVec
	containerOpDuration *prometheus.HistogramVec
}

// NewRunnerRecorder builds the runner recorder on the registry of api, so the
// /metrics of the API serves the runner metrics too. If api is disabled, the
// returned recorder discards all observations.
func NewRunnerRecorder(api *APIRecorder) *RunnerRecorder {
	reg := api.Registry()
	if reg == nil {
		return &RunnerRecorder{}
	}
	httpReq, httpDur := buildHTTPMetrics(reg, RoleRunner)
	// The metric names say container: dashboards of the upstream service use
	// these names.
	containerOps := prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace:   Namespace,
			Name:        "container_operations_total",
			Help:        "Sandbox lifecycle operations performed by the runner, labeled by operation and result.",
			ConstLabels: prometheus.Labels{"role": RoleRunner},
		},
		[]string{"operation", "result"},
	)
	containerOpDuration := prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace:   Namespace,
			Name:        "container_operation_duration_seconds",
			Help:        "Duration of runner sandbox lifecycle operations in seconds, labeled by operation.",
			Buckets:     containerOpBuckets,
			ConstLabels: prometheus.Labels{"role": RoleRunner},
		},
		[]string{"operation"},
	)
	reg.MustRegister(containerOps, containerOpDuration)
	return &RunnerRecorder{
		reg:                 reg,
		httpRequests:        httpReq,
		httpDuration:        httpDur,
		httpInflight:        buildInflightGauge(reg, RoleRunner),
		httpLimited:         buildLimitMetrics(reg, RoleRunner),
		containerOps:        containerOps,
		containerOpDuration: containerOpDuration,
	}
}

// Enabled reports whether metrics observations are active.
func (r *RunnerRecorder) Enabled() bool { return r.reg != nil }

// ObserveHTTP records a finished HTTP request.
func (r *RunnerRecorder) ObserveHTTP(route, method string, status int, dur time.Duration) {
	if r.reg == nil {
		return
	}
	r.httpRequests.WithLabelValues(route, method, strconv.Itoa(status)).Inc()
	r.httpDuration.WithLabelValues(route, method).Observe(dur.Seconds())
}

// AddHTTPInFlight moves the gauge of HTTP requests in progress by delta.
func (r *RunnerRecorder) AddHTTPInFlight(delta float64) {
	if r.reg == nil {
		return
	}
	r.httpInflight.Add(delta)
}

// ObserveRequestLimited records a request turned away by the given limit
// (LimitSandbox).
func (r *RunnerRecorder) ObserveRequestLimited(limit string) {
	if r == nil || r.reg == nil {
		return
	}
	r.httpLimited.WithLabelValues(limit).Inc()
}

// RequestsLimitedCount returns the counter value for requests turned away by
// the given limit. Intended for tests in other packages.
func (r *RunnerRecorder) RequestsLimitedCount(limit string) float64 {
	if r == nil || r.reg == nil {
		return 0
	}
	return testutil.ToFloat64(r.httpLimited.WithLabelValues(limit))
}

// ObserveContainerOp records the outcome and duration of a sandbox lifecycle
// operation.
func (r *RunnerRecorder) ObserveContainerOp(operation string, success bool, dur time.Duration) {
	if r.reg == nil {
		return
	}
	r.containerOps.WithLabelValues(operation, resultLabel(success)).Inc()
	r.containerOpDuration.WithLabelValues(operation).Observe(dur.Seconds())
}

// ContainerOpCount returns the counter value for a runner lifecycle operation.
// Intended for tests in other packages.
func (r *RunnerRecorder) ContainerOpCount(operation string, success bool) float64 {
	if r.reg == nil {
		return 0
	}
	return testutil.ToFloat64(r.containerOps.WithLabelValues(operation, resultLabel(success)))
}

func resultLabel(success bool) string {
	if success {
		return "success"
	}
	return "error"
}
