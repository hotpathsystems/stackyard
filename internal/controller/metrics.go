package controller

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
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

var githubRateLimitObserved = prometheus.NewGauge(prometheus.GaugeOpts{
	Name: "stackyard_github_ratelimit_observed_timestamp_seconds",
	Help: "Unix time of the last GitHub response that carried a rate limit; a stale value means stackyard_github_ratelimit_remaining is stale too.",
})

var registryLookupSeconds = prometheus.NewHistogram(prometheus.HistogramOpts{
	Name:    "stackyard_registry_lookup_seconds",
	Help:    "Duration of container registry manifest lookups (cache hits excluded).",
	Buckets: prometheus.DefBuckets,
})

func init() {
	metrics.Registry.MustRegister(reconcileErrors, phaseDuration, githubRateLimitRemaining, githubRateLimitObserved, registryLookupSeconds)
}

// ObserveRegistryLookup records the duration of one registry round trip.
func ObserveRegistryLookup(d time.Duration) { registryLookupSeconds.Observe(d.Seconds()) }

// ObserveRateLimit records GitHub's remaining request budget.
func ObserveRateLimit(remaining int) {
	githubRateLimitRemaining.Set(float64(remaining))
	githubRateLimitObserved.SetToCurrentTime()
}

func failed(reason string) { reconcileErrors.WithLabelValues(reason).Inc() }

// phase starts timing a phase; call the result when it ends.
func phase(name string) func() {
	start := time.Now()
	return func() { phaseDuration.WithLabelValues(name).Observe(time.Since(start).Seconds()) }
}

// Environment phases reported by stackyard_environments.
const (
	phaseReady       = "Ready"
	phaseNotReady    = "NotReady"
	phaseExpired     = "Expired"
	phasePinned      = "Pinned"
	phaseTerminating = "Terminating"
	phaseCapacity    = "CapacityExceeded"
)

var (
	environmentsDesc = prometheus.NewDesc("stackyard_environments", "Environments by phase.", []string{"phase"}, nil)
	finalizerAgeDesc = prometheus.NewDesc("stackyard_finalizer_age_seconds",
		"Age of the oldest deletion still waiting on the stackyard finalizer, per namespace. Alert when it stays high.", []string{"namespace"}, nil)
)

// envCollector reads the Environment cache at scrape time, so the gauges are
// never stale and need no bookkeeping in Reconcile. SetupWithManager points
// reader at the manager's cached client (last call wins).
type envCollector struct {
	reader atomic.Pointer[client.Client]
	now    func() time.Time
}

var envMetrics = &envCollector{now: time.Now}

func init() { metrics.Registry.MustRegister(envMetrics) }

func (c *envCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- environmentsDesc
	ch <- finalizerAgeDesc
}

func (c *envCollector) Collect(ch chan<- prometheus.Metric) {
	// A failed scrape must be visible: an invalid metric fails the whole scrape
	// instead of leaving the series silently absent (absent looks like zero).
	fail := func(err error) {
		failed("MetricsList")
		slog.Error("collect environment metrics", "err", err)
		ch <- prometheus.NewInvalidMetric(environmentsDesc, err)
		ch <- prometheus.NewInvalidMetric(finalizerAgeDesc, err)
	}
	rd := c.reader.Load()
	if rd == nil {
		fail(errors.New("environment reader not set"))
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var list v1.EnvironmentList
	if err := (*rd).List(ctx, &list); err != nil {
		fail(err)
		return
	}
	counts := map[string]float64{phaseReady: 0, phaseNotReady: 0, phaseExpired: 0, phasePinned: 0, phaseTerminating: 0, phaseCapacity: 0}
	age := map[string]float64{}
	for i := range list.Items {
		e := &list.Items[i]
		counts[envPhase(e)]++
		if !e.DeletionTimestamp.IsZero() && controllerutil.ContainsFinalizer(e, Finalizer) {
			age[e.Namespace] = max(age[e.Namespace], c.now().Sub(e.DeletionTimestamp.Time).Seconds())
		}
	}
	for p, n := range counts {
		ch <- prometheus.MustNewConstMetric(environmentsDesc, prometheus.GaugeValue, n, p)
	}
	for ns, s := range age {
		ch <- prometheus.MustNewConstMetric(finalizerAgeDesc, prometheus.GaugeValue, s, ns)
	}
}

func envPhase(e *v1.Environment) string {
	ready := meta.FindStatusCondition(e.Status.Conditions, CondReady)
	expired := meta.FindStatusCondition(e.Status.Conditions, CondExpired)
	switch {
	case !e.DeletionTimestamp.IsZero():
		return phaseTerminating
	case expired != nil && expired.Status == metav1.ConditionTrue:
		if expired.Reason == ReasonPinned {
			return phasePinned
		}
		return phaseExpired
	case ready != nil && ready.Status == metav1.ConditionTrue:
		return phaseReady
	case ready != nil && ready.Reason == v1.ReasonCapacityExceeded:
		return phaseCapacity
	}
	return phaseNotReady
}
