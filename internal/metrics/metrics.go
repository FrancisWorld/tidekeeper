// Package metrics defines the Prometheus metrics exported by the operator.
// They complement the controller-runtime built-ins (reconcile counters,
// workqueue depth) with rollout-level signals.
package metrics

import (
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// phases are the values of the phase label.
var phases = []string{"Progressing", "Paused", "Succeeded", "RolledBack"}

// Metrics holds every collector of the operator.
type Metrics struct {
	rolloutPhase   *prometheus.GaugeVec
	canaryWeight   *prometheus.GaugeVec
	completed      *prometheus.CounterVec
	analysisRuns   *prometheus.CounterVec
	queryDuration  *prometheus.HistogramVec
	routeConflicts prometheus.Counter
}

// New builds the collectors and registers them with reg.
func New(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		rolloutPhase: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tidekeeper_rollout_phase",
			Help: "Current phase of each rollout: 1 for the active phase label, 0 for the others.",
		}, []string{"namespace", "name", "phase"}),
		canaryWeight: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tidekeeper_rollout_canary_weight_percent",
			Help: "Percentage of traffic the controller currently routes to the candidate.",
		}, []string{"namespace", "name"}),
		completed: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tidekeeper_rollouts_completed_total",
			Help: "Rollouts that reached a terminal phase, by result (succeeded or rolled_back).",
		}, []string{"result"}),
		analysisRuns: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tidekeeper_analysis_runs_total",
			Help: "Analysis runs by aggregated result (pass, fail or inconclusive).",
		}, []string{"result"}),
		queryDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "tidekeeper_metric_query_duration_seconds",
			Help:    "Duration of metric queries sent to the provider, by outcome.",
			Buckets: prometheus.ExponentialBuckets(0.005, 2, 12),
		}, []string{"result"}),
		routeConflicts: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "tidekeeper_route_update_conflicts_total",
			Help: "HTTPRoute updates that hit a resourceVersion conflict and were retried.",
		}),
	}
	reg.MustRegister(m.rolloutPhase, m.canaryWeight, m.completed, m.analysisRuns, m.queryDuration, m.routeConflicts)
	return m
}

// SetRollout publishes the phase and weight of one rollout.
func (m *Metrics) SetRollout(namespace, name, phase string, weight int32) {
	for _, p := range phases {
		v := 0.0
		if p == phase {
			v = 1
		}
		m.rolloutPhase.WithLabelValues(namespace, name, p).Set(v)
	}
	m.canaryWeight.WithLabelValues(namespace, name).Set(float64(weight))
}

// ForgetRollout drops the series of a deleted rollout.
func (m *Metrics) ForgetRollout(namespace, name string) {
	m.rolloutPhase.DeletePartialMatch(prometheus.Labels{"namespace": namespace, "name": name})
	m.canaryWeight.DeleteLabelValues(namespace, name)
}

// RolloutCompleted counts a rollout that reached a terminal phase.
func (m *Metrics) RolloutCompleted(result string) { m.completed.WithLabelValues(result).Inc() }

// AnalysisRun counts one analysis run.
func (m *Metrics) AnalysisRun(result string) {
	m.analysisRuns.WithLabelValues(strings.ToLower(result)).Inc()
}

// ObserveQuery records the latency of one metric query.
func (m *Metrics) ObserveQuery(result string, d time.Duration) {
	m.queryDuration.WithLabelValues(strings.ToLower(result)).Observe(d.Seconds())
}

// RouteConflict counts a retried HTTPRoute update.
func (m *Metrics) RouteConflict() { m.routeConflicts.Inc() }
