package metrics

import (
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestSetRolloutExposesExactlyOnePhase(t *testing.T) {
	m := New(prometheus.NewRegistry())
	m.SetRollout("shop", "checkout", "Paused", 25)
	m.SetRollout("shop", "checkout", "Progressing", 50)

	if got := testutil.ToFloat64(m.rolloutPhase.WithLabelValues("shop", "checkout", "Progressing")); got != 1 {
		t.Errorf("Progressing = %v, want 1", got)
	}
	if got := testutil.ToFloat64(m.rolloutPhase.WithLabelValues("shop", "checkout", "Paused")); got != 0 {
		t.Errorf("Paused = %v, want 0 after leaving the phase", got)
	}
	if got := testutil.ToFloat64(m.canaryWeight.WithLabelValues("shop", "checkout")); got != 50 {
		t.Errorf("weight = %v, want 50", got)
	}
}

func TestForgetRolloutRemovesOnlyThatRollout(t *testing.T) {
	m := New(prometheus.NewRegistry())
	m.SetRollout("shop", "a", "Progressing", 10)
	m.SetRollout("shop", "b", "Progressing", 10)
	m.ForgetRollout("shop", "a")

	if n := testutil.CollectAndCount(m.rolloutPhase); n != len(phases) {
		t.Errorf("phase series = %d, want %d (rollout b only)", n, len(phases))
	}
	if n := testutil.CollectAndCount(m.canaryWeight); n != 1 {
		t.Errorf("weight series = %d, want 1", n)
	}
}

func TestCounters(t *testing.T) {
	m := New(prometheus.NewRegistry())
	m.RolloutCompleted("succeeded")
	m.AnalysisRun("Fail")
	m.AnalysisRun("fail")
	m.ObserveQuery("Pass", 20*time.Millisecond)
	m.RouteConflict()

	if got := testutil.ToFloat64(m.completed.WithLabelValues("succeeded")); got != 1 {
		t.Errorf("completed = %v", got)
	}
	if got := testutil.ToFloat64(m.analysisRuns.WithLabelValues("fail")); got != 2 {
		t.Errorf("analysis runs = %v, want 2 (labels are lower-cased)", got)
	}
	if got := testutil.ToFloat64(m.routeConflicts); got != 1 {
		t.Errorf("conflicts = %v", got)
	}
	if n := testutil.CollectAndCount(m.queryDuration); n != 1 {
		t.Errorf("histogram series = %d", n)
	}
}

// TestDashboardOnlyUsesExportedMetrics keeps the Grafana dashboard honest: a
// renamed metric breaks this test instead of silently emptying a panel.
func TestDashboardOnlyUsesExportedMetrics(t *testing.T) {
	raw, err := os.ReadFile("../../charts/tidekeeper/dashboards/tidekeeper-overview.json")
	if err != nil {
		t.Fatal(err)
	}

	reg := prometheus.NewRegistry()
	m := New(reg)
	m.SetRollout("n", "r", "Progressing", 1)
	m.RolloutCompleted("succeeded")
	m.AnalysisRun("pass")
	m.ObserveQuery("pass", time.Millisecond)
	m.RouteConflict()
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	exported := map[string]bool{}
	for _, f := range families {
		exported[f.GetName()] = true
	}

	used := regexp.MustCompile(`tidekeeper_[a-z_]+`).FindAllString(string(raw), -1)
	if len(used) == 0 {
		t.Fatal("dashboard references no tidekeeper metrics")
	}
	for _, name := range used {
		base := name
		for _, suffix := range []string{"_bucket", "_sum", "_count"} {
			base = strings.TrimSuffix(base, suffix)
		}
		if !exported[base] {
			t.Errorf("dashboard uses %q, which the operator does not export", name)
		}
	}
}
