package controller

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

var (
	reconcileErrors = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "stackyard_reconcile_errors_total",
		Help: "Reconcile failures and terminal outcomes by reason.",
	}, []string{"reason"})
	phaseDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "stackyard_phase_duration_seconds",
		Help:    "Duration of each reconcile phase.",
		Buckets: prometheus.DefBuckets,
	}, []string{"phase"})
)

var githubRateLimitRemaining = prometheus.NewGauge(prometheus.GaugeOpts{
	Name: "stackyard_github_ratelimit_remaining",
	Help: "X-RateLimit-Remaining from the most recent GitHub response.",
})

var registryLookupSeconds = prometheus.NewHistogram(prometheus.HistogramOpts{
	Name:    "stackyard_registry_lookup_seconds",
	Help:    "Duration of container registry manifest lookups (cache hits excluded).",
	Buckets: prometheus.DefBuckets,
})

func init() {
	metrics.Registry.MustRegister(reconcileErrors, phaseDuration, githubRateLimitRemaining, registryLookupSeconds)
}

// ObserveRegistryLookup records the duration of one registry round trip.
func ObserveRegistryLookup(d time.Duration) { registryLookupSeconds.Observe(d.Seconds()) }

// ObserveRateLimit records GitHub's remaining request budget.
func ObserveRateLimit(remaining int) { githubRateLimitRemaining.Set(float64(remaining)) }

func failed(reason string) { reconcileErrors.WithLabelValues(reason).Inc() }

// phase starts timing a phase; call the result when it ends.
func phase(name string) func() {
	start := time.Now()
	return func() { phaseDuration.WithLabelValues(name).Observe(time.Since(start).Seconds()) }
}
