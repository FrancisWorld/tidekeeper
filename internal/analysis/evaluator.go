package analysis

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/FrancisWorld/tidekeeper/api/v1alpha1"
	"github.com/FrancisWorld/tidekeeper/internal/rollout"
)

// Evaluator runs the metrics of one analysis pass.
type Evaluator interface {
	Evaluate(ctx context.Context, templates []v1alpha1.MetricTemplate, vars Vars) Result
}

// Result is the outcome of one analysis pass.
type Result struct {
	// Sample is what the state machine consumes.
	Sample rollout.Sample
	// Metrics is the per-metric detail published in the status.
	Metrics []v1alpha1.MetricResult
}

// Runner is the default Evaluator. It queries all metrics of a pass in
// parallel, each bounded by its own timeout.
type Runner struct {
	Provider Provider
	// Observe, when set, is told how long each query took and how it ended.
	Observe func(result v1alpha1.MetricResultStatus, took time.Duration)
}

var _ Evaluator = (*Runner)(nil)

// Evaluate implements Evaluator. Results keep the order of templates.
func (r *Runner) Evaluate(ctx context.Context, templates []v1alpha1.MetricTemplate, vars Vars) Result {
	results := make([]v1alpha1.MetricResult, len(templates))
	var wg sync.WaitGroup
	for i := range templates {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = r.measure(ctx, &templates[i], vars)
		}()
	}
	wg.Wait()
	return Result{Sample: aggregate(results), Metrics: results}
}

func (r *Runner) measure(ctx context.Context, t *v1alpha1.MetricTemplate, vars Vars) v1alpha1.MetricResult {
	start := time.Now()
	res := r.query(ctx, t, vars)
	if r.Observe != nil {
		r.Observe(res.Result, time.Since(start))
	}
	return res
}

func (r *Runner) query(ctx context.Context, t *v1alpha1.MetricTemplate, vars Vars) v1alpha1.MetricResult {
	res := v1alpha1.MetricResult{Name: t.Name}
	query, err := RenderQuery(t.Spec.Query, vars)
	if err != nil {
		res.Result, res.Message = v1alpha1.MetricError, err.Error()
		return res
	}

	qctx, cancel := context.WithTimeout(ctx, t.Spec.Timeout.Duration)
	defer cancel()
	value, err := r.Provider.Query(qctx, t.Spec.Provider.Prometheus.Address, query)
	switch {
	case errors.Is(err, ErrNoData):
		if t.Spec.NoData == v1alpha1.NoDataIgnore {
			res.Result, res.Message = v1alpha1.MetricSkipped, "no data (ignored)"
		} else {
			res.Result, res.Message = v1alpha1.MetricFail, "no data"
		}
		return res
	case err != nil:
		res.Result, res.Message = v1alpha1.MetricError, err.Error()
		return res
	}

	cond := t.Spec.SuccessCondition
	threshold := cond.Threshold.AsApproximateFloat64()
	res.Value = fmt.Sprintf("%g", value)
	if Compare(cond.Operator, value, threshold) {
		res.Result = v1alpha1.MetricPass
	} else {
		res.Result = v1alpha1.MetricFail
	}
	res.Message = fmt.Sprintf("%g %s %g is %t", value, cond.Operator, threshold, res.Result == v1alpha1.MetricPass)
	return res
}

// Compare applies the operator as `value <op> threshold`. An unknown
// operator never passes.
func Compare(op v1alpha1.Operator, value, threshold float64) bool {
	switch op {
	case v1alpha1.OperatorLess:
		return value < threshold
	case v1alpha1.OperatorLessEqual:
		return value <= threshold
	case v1alpha1.OperatorGreater:
		return value > threshold
	case v1alpha1.OperatorGreaterEqual:
		return value >= threshold
	case v1alpha1.OperatorEqual:
		return value == threshold
	default:
		return false
	}
}

// aggregate folds per-metric results into the single verdict of a run.
func aggregate(results []v1alpha1.MetricResult) rollout.Sample {
	var failed, skipped []string
	passed := 0
	for _, m := range results {
		switch m.Result {
		case v1alpha1.MetricPass:
			passed++
		case v1alpha1.MetricFail, v1alpha1.MetricError:
			failed = append(failed, m.Name+": "+m.Message)
		case v1alpha1.MetricSkipped:
			skipped = append(skipped, m.Name+": "+m.Message)
		}
	}
	switch {
	case len(failed) > 0:
		return rollout.Sample{Result: rollout.SampleFail, Summary: strings.Join(failed, "; ")}
	case passed > 0:
		return rollout.Sample{Result: rollout.SamplePass}
	default:
		return rollout.Sample{Result: rollout.SampleInconclusive, Summary: strings.Join(skipped, "; ")}
	}
}
