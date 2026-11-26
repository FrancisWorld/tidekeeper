package rollout

import (
	"math/rand"
	"testing"
	"time"
)

var t0 = time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)

func steps(weights ...int32) []Step {
	out := make([]Step, len(weights))
	for i, w := range weights {
		out[i] = Step{Weight: w, Duration: time.Minute}
	}
	return out
}

func analysisCfg() *AnalysisConfig {
	return &AnalysisConfig{Interval: 10 * time.Second, InitialDelay: 5 * time.Second, FailureLimit: 3}
}

func progressing(idx int32, started time.Time) State {
	return State{Phase: PhaseProgressing, Revision: "v2", StepIndex: idx, StepStartedAt: started}
}

func input(now time.Time, st State, s []Step) Input {
	return Input{Now: now, Revision: "v2", Steps: s, ApprovedStep: -1, State: st}
}

func hasEvent(tr Transition, reason string) bool {
	for _, e := range tr.Events {
		if e.Reason == reason {
			return true
		}
	}
	return false
}

func TestNextWithoutAnalysis(t *testing.T) {
	tests := []struct {
		name         string
		in           Input
		wantPhase    Phase
		wantStep     int32
		wantWeight   int32
		wantPromoted bool
		wantRequeue  time.Duration
		wantEvent    string
	}{
		{
			name:       "fresh object starts at the first step",
			in:         input(t0, State{}, steps(10, 50)),
			wantPhase:  PhaseProgressing,
			wantStep:   0,
			wantWeight: 10, wantRequeue: time.Minute, wantEvent: "RolloutStarted",
		},
		{
			name:       "holding a step reports the time left",
			in:         input(t0.Add(20*time.Second), progressing(0, t0), steps(10, 50)),
			wantPhase:  PhaseProgressing,
			wantStep:   0,
			wantWeight: 10, wantRequeue: 40 * time.Second,
		},
		{
			name:       "elapsed duration advances to the next step",
			in:         input(t0.Add(time.Minute), progressing(0, t0), steps(10, 50)),
			wantPhase:  PhaseProgressing,
			wantStep:   1,
			wantWeight: 50, wantRequeue: time.Minute, wantEvent: "StepEntered",
		},
		{
			name:       "finishing the last step promotes",
			in:         input(t0.Add(time.Minute), progressing(1, t0), steps(10, 50)),
			wantPhase:  PhaseSucceeded,
			wantStep:   1,
			wantWeight: 100, wantPromoted: true, wantEvent: "Promoted",
		},
		{
			name: "zero duration advances on the next tick",
			in: input(t0, progressing(NotStarted, t0), []Step{
				{Weight: 10}, {Weight: 20},
			}),
			wantPhase:  PhaseProgressing,
			wantStep:   0,
			wantWeight: 10, wantRequeue: immediately,
		},
		{
			name:       "an out-of-range step index holds instead of promoting",
			in:         input(t0, progressing(3, t0), steps(10, 50)),
			wantPhase:  PhaseProgressing,
			wantStep:   3,
			wantWeight: 50, wantEvent: "InvalidStepIndex",
		},
		{
			name:      "succeeded is terminal and routes nothing to the canary",
			in:        input(t0, State{Phase: PhaseSucceeded, Revision: "v2", StepIndex: 1}, steps(10, 50)),
			wantPhase: PhaseSucceeded, wantStep: 1, wantWeight: 0,
		},
		{
			name:      "rolled back is terminal",
			in:        input(t0, State{Phase: PhaseRolledBack, Revision: "v2", StepIndex: 1}, steps(10, 50)),
			wantPhase: PhaseRolledBack, wantStep: 1, wantWeight: 0,
		},
		{
			name:       "a new revision supersedes an in-flight rollout",
			in:         input(t0, State{Phase: PhaseProgressing, Revision: "v1", StepIndex: 1, StepStartedAt: t0}, steps(10, 50)),
			wantPhase:  PhaseProgressing,
			wantStep:   0,
			wantWeight: 10, wantRequeue: time.Minute, wantEvent: "RolloutStarted",
		},
		{
			name:       "a new revision restarts after a rollback",
			in:         input(t0, State{Phase: PhaseRolledBack, Revision: "v1", StepIndex: 0}, steps(10, 50)),
			wantPhase:  PhaseProgressing,
			wantStep:   0,
			wantWeight: 10, wantRequeue: time.Minute, wantEvent: "RolloutStarted",
		},
		{
			name:       "a new revision restarts after a promotion",
			in:         input(t0, State{Phase: PhaseSucceeded, Revision: "v1", StepIndex: 1}, steps(10, 50)),
			wantPhase:  PhaseProgressing,
			wantStep:   0,
			wantWeight: 10, wantRequeue: time.Minute, wantEvent: "RolloutStarted",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tr := Next(tc.in)
			if tr.State.Phase != tc.wantPhase {
				t.Errorf("phase = %s, want %s", tr.State.Phase, tc.wantPhase)
			}
			if tr.State.StepIndex != tc.wantStep {
				t.Errorf("step = %d, want %d", tr.State.StepIndex, tc.wantStep)
			}
			if tr.CanaryWeight != tc.wantWeight {
				t.Errorf("weight = %d, want %d", tr.CanaryWeight, tc.wantWeight)
			}
			if tr.Promoted != tc.wantPromoted {
				t.Errorf("promoted = %v, want %v", tr.Promoted, tc.wantPromoted)
			}
			if tr.RequeueAfter != tc.wantRequeue {
				t.Errorf("requeue = %s, want %s", tr.RequeueAfter, tc.wantRequeue)
			}
			if tc.wantEvent != "" && !hasEvent(tr, tc.wantEvent) {
				t.Errorf("missing event %q in %+v", tc.wantEvent, tr.Events)
			}
		})
	}
}

func TestNextDoesNotMutateItsInput(t *testing.T) {
	in := input(t0.Add(time.Minute), progressing(0, t0), steps(10, 50))
	before := in.State
	Next(in)
	if in.State.StepIndex != before.StepIndex || !in.State.StepStartedAt.Equal(before.StepStartedAt) {
		t.Fatal("Next mutated the input state")
	}
}

func TestAnalysisDue(t *testing.T) {
	cfg := analysisCfg()
	base := progressing(0, t0)
	withLast := base
	withLast.LastAnalysisAt = ptr(t0.Add(5 * time.Second))
	satisfied := base
	satisfied.SuccessfulRuns = 1

	tests := []struct {
		name string
		mod  func(*Input)
		want bool
	}{
		{"not before the initial delay", func(in *Input) { in.Now = t0.Add(4 * time.Second) }, false},
		{"first run after the initial delay", func(in *Input) { in.Now = t0.Add(5 * time.Second) }, true},
		{"not before the interval", func(in *Input) { in.State = withLast; in.Now = t0.Add(14 * time.Second) }, false},
		{"after the interval", func(in *Input) { in.State = withLast; in.Now = t0.Add(15 * time.Second) }, true},
		{"never without analysis config", func(in *Input) { in.Analysis = nil; in.Now = t0.Add(time.Hour) }, false},
		{"never while paused by the user", func(in *Input) { in.Paused = true; in.Now = t0.Add(time.Hour) }, false},
		{"never while paused by a gate", func(in *Input) { in.State.Phase = PhasePaused; in.Now = t0.Add(time.Hour) }, false},
		{"never for a superseded revision", func(in *Input) { in.Revision = "v3"; in.Now = t0.Add(time.Hour) }, false},
		{"never before the first step", func(in *Input) { in.State.StepIndex = NotStarted; in.Now = t0.Add(time.Hour) }, false},
		{"never once the hold is over and evidence exists", func(in *Input) { in.State = satisfied; in.Now = t0.Add(2 * time.Minute) }, false},
		{"still while holding with evidence", func(in *Input) {
			in.State = satisfied
			in.State.LastAnalysisAt = ptr(t0)
			in.Now = t0.Add(30 * time.Second)
		}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := input(t0, base, steps(10, 50))
			in.Analysis = cfg
			tc.mod(&in)
			if got := AnalysisDue(in); got != tc.want {
				t.Fatalf("AnalysisDue = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNextAnalysis(t *testing.T) {
	cfg := analysisCfg()
	pass := &Sample{Result: SamplePass}
	fail := &Sample{Result: SampleFail, Summary: "error-rate: 0.2 not < 0.01"}
	maybe := &Sample{Result: SampleInconclusive, Summary: "latency: no data"}

	type want struct {
		phase    Phase
		step     int32
		weight   int32
		failures int32
		runs     int32
		requeue  time.Duration
		event    string
	}
	tests := []struct {
		name  string
		state func() State
		now   time.Time
		step  []Step
		smp   *Sample
		want  want
	}{
		{
			name:  "first failure is tolerated",
			state: func() State { return progressing(0, t0) },
			now:   t0.Add(5 * time.Second), smp: fail,
			want: want{phase: PhaseProgressing, weight: 10, failures: 1, requeue: 10 * time.Second},
		},
		{
			name: "limit reached rolls back",
			state: func() State {
				s := progressing(0, t0)
				s.ConsecutiveFailures = 2
				return s
			},
			now: t0.Add(25 * time.Second), smp: fail,
			want: want{phase: PhaseRolledBack, weight: 0, failures: 3, event: "RolledBack"},
		},
		{
			name: "a passing run resets the failure streak",
			state: func() State {
				s := progressing(0, t0)
				s.ConsecutiveFailures = 2
				return s
			},
			now: t0.Add(25 * time.Second), smp: pass,
			want: want{phase: PhaseProgressing, weight: 10, runs: 1, requeue: 10 * time.Second},
		},
		{
			name:  "inconclusive counts for nothing",
			state: func() State { return progressing(0, t0) },
			now:   t0.Add(5 * time.Second), smp: maybe,
			want: want{phase: PhaseProgressing, weight: 10, requeue: 10 * time.Second},
		},
		{
			name: "elapsed hold without evidence keeps waiting",
			state: func() State {
				s := progressing(0, t0)
				s.LastAnalysisAt = ptr(t0.Add(55 * time.Second))
				return s
			},
			now: t0.Add(65 * time.Second), smp: nil,
			want: want{phase: PhaseProgressing, weight: 10, requeue: 10 * time.Second, step: 0},
		},
		{
			name: "elapsed hold with a passing run advances",
			state: func() State {
				s := progressing(0, t0)
				s.SuccessfulRuns = 1
				s.LastAnalysisAt = ptr(t0.Add(50 * time.Second))
				return s
			},
			now: t0.Add(time.Minute), smp: nil,
			want: want{phase: PhaseProgressing, step: 1, weight: 50, requeue: 5 * time.Second, event: "StepEntered"},
		},
		{
			name: "a pass that lands after the hold advances in the same call",
			state: func() State {
				s := progressing(0, t0)
				s.LastAnalysisAt = ptr(t0.Add(55 * time.Second))
				return s
			},
			now: t0.Add(65 * time.Second), smp: pass,
			want: want{phase: PhaseProgressing, step: 1, weight: 50, requeue: 5 * time.Second, event: "StepEntered"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := input(tc.now, tc.state(), steps(10, 50))
			in.Analysis = cfg
			in.Sample = tc.smp
			tr := Next(in)
			got := want{
				phase: tr.State.Phase, step: tr.State.StepIndex, weight: tr.CanaryWeight,
				failures: tr.State.ConsecutiveFailures, runs: tr.State.SuccessfulRuns, requeue: tr.RequeueAfter,
			}
			if tc.want.event != "" && !hasEvent(tr, tc.want.event) {
				t.Errorf("missing event %q in %+v", tc.want.event, tr.Events)
			}
			tc.want.event = ""
			if got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestEvidenceIsRequiredEvenForZeroDuration(t *testing.T) {
	in := input(t0.Add(time.Hour), progressing(0, t0), []Step{{Weight: 10}, {Weight: 100}})
	in.Analysis = analysisCfg()
	if tr := Next(in); tr.State.StepIndex != 0 || tr.State.Phase != PhaseProgressing {
		t.Fatalf("advanced without a passing analysis run: %+v", tr.State)
	}
	in.State.SuccessfulRuns = 1
	if tr := Next(in); tr.State.StepIndex != 1 {
		t.Fatalf("did not advance with evidence: %+v", tr.State)
	}
}

func TestStepAdvanceResetsAnalysisCounters(t *testing.T) {
	st := progressing(0, t0)
	st.SuccessfulRuns = 2
	st.ConsecutiveFailures = 1
	st.LastAnalysisAt = ptr(t0.Add(30 * time.Second))
	in := input(t0.Add(time.Minute), st, steps(10, 50))
	in.Analysis = analysisCfg()
	tr := Next(in)
	if tr.State.SuccessfulRuns != 0 || tr.State.ConsecutiveFailures != 0 || tr.State.LastAnalysisAt != nil {
		t.Fatalf("counters not reset: %+v", tr.State)
	}
	if tr.State.StepStartedAt != in.Now {
		t.Fatalf("step start not reset: %v", tr.State.StepStartedAt)
	}
}

func TestApprovalGate(t *testing.T) {
	s := steps(10, 50, 100)
	s[1].RequireApproval = true

	tests := []struct {
		name         string
		state        State
		approved     int32
		wantPhase    Phase
		wantStep     int32
		wantReason   PauseReason
		wantWeight   int32
		wantPromoted bool
	}{
		{"closes the gate after the hold", progressing(1, t0), -1, PhasePaused, 1, PauseAwaitingApproval, 50, false},
		{"an approval for an earlier step does not open it", progressing(1, t0), 0, PhasePaused, 1, PauseAwaitingApproval, 50, false},
		{"an exact approval skips the gate", progressing(1, t0), 1, PhaseProgressing, 2, PauseNone, 100, false},
		{"a higher approval skips the gate", progressing(1, t0), 7, PhaseProgressing, 2, PauseNone, 100, false},
		{
			"stays closed while unapproved",
			State{Phase: PhasePaused, PauseReason: PauseAwaitingApproval, Revision: "v2", StepIndex: 1, StepStartedAt: t0, PausedAt: ptr(t0)},
			0, PhasePaused, 1, PauseAwaitingApproval, 50, false,
		},
		{
			"opens when approved later",
			State{Phase: PhasePaused, PauseReason: PauseAwaitingApproval, Revision: "v2", StepIndex: 1, StepStartedAt: t0, PausedAt: ptr(t0)},
			1, PhaseProgressing, 2, PauseNone, 100, false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := input(t0.Add(time.Hour), tc.state, s)
			in.ApprovedStep = tc.approved
			tr := Next(in)
			if tr.State.Phase != tc.wantPhase || tr.State.StepIndex != tc.wantStep ||
				tr.State.PauseReason != tc.wantReason || tr.CanaryWeight != tc.wantWeight {
				t.Fatalf("got phase=%s step=%d reason=%q weight=%d", tr.State.Phase, tr.State.StepIndex, tr.State.PauseReason, tr.CanaryWeight)
			}
			if tc.wantPhase == PhasePaused && tr.State.PausedAt == nil {
				t.Error("PausedAt not recorded")
			}
		})
	}
}

func TestOutOfRangeIndexNeverPromotesOnAnyPath(t *testing.T) {
	s := steps(10, 50)
	gate := State{Phase: PhasePaused, PauseReason: PauseAwaitingApproval, Revision: "v2", StepIndex: 5, PausedAt: ptr(t0)}
	cases := map[string]Input{
		"progressing":   input(t0.Add(time.Hour), progressing(5, t0), s),
		"approved gate": func() Input { in := input(t0.Add(time.Hour), gate, s); in.ApprovedStep = 9; return in }(),
		"with an analysis": func() Input {
			in := input(t0.Add(time.Hour), progressing(2, t0), s)
			in.Analysis = analysisCfg()
			in.Sample = &Sample{Result: SamplePass}
			return in
		}(),
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			tr := Next(in)
			if tr.Promoted || tr.State.Phase.Terminal() || tr.CanaryWeight != 50 {
				t.Fatalf("got %+v weight=%d promoted=%v", tr.State, tr.CanaryWeight, tr.Promoted)
			}
			// Repeating the decision on its own output must not repeat the warning.
			in.State = tr.State
			if again := Next(in); len(again.Events) != 0 {
				t.Fatalf("event repeated: %+v", again.Events)
			}
		})
	}
}

func TestApprovingTheLastStepPromotes(t *testing.T) {
	s := steps(10, 50)
	s[1].RequireApproval = true
	in := input(t0.Add(time.Hour), progressing(1, t0), s)
	in.ApprovedStep = 1
	tr := Next(in)
	if tr.State.Phase != PhaseSucceeded || !tr.Promoted || tr.CanaryWeight != 100 {
		t.Fatalf("got %+v", tr)
	}
}

func TestManualPauseAndResume(t *testing.T) {
	s := steps(10, 50)

	t.Run("pausing freezes the weight and stops timers", func(t *testing.T) {
		in := input(t0.Add(30*time.Second), progressing(0, t0), s)
		in.Paused = true
		tr := Next(in)
		if tr.State.Phase != PhasePaused || tr.State.PauseReason != PauseManual || tr.CanaryWeight != 10 {
			t.Fatalf("got %+v weight=%d", tr.State, tr.CanaryWeight)
		}
		if tr.RequeueAfter != 0 || !hasEvent(tr, "Paused") {
			t.Fatalf("requeue=%s events=%+v", tr.RequeueAfter, tr.Events)
		}
	})

	t.Run("a paused rollout does not advance even when time passes", func(t *testing.T) {
		st := progressing(0, t0)
		st.Phase, st.PauseReason, st.PausedAt = PhasePaused, PauseManual, ptr(t0.Add(30*time.Second))
		in := input(t0.Add(time.Hour), st, s)
		in.Paused = true
		tr := Next(in)
		if tr.State.StepIndex != 0 || tr.State.Phase != PhasePaused || len(tr.Events) != 0 {
			t.Fatalf("got %+v", tr)
		}
	})

	t.Run("resuming credits the paused time back to the step", func(t *testing.T) {
		st := progressing(0, t0)
		st.Phase, st.PauseReason, st.PausedAt = PhasePaused, PauseManual, ptr(t0.Add(30*time.Second))
		in := input(t0.Add(time.Hour), st, s)
		tr := Next(in)
		if tr.State.Phase != PhaseProgressing || tr.State.PausedAt != nil || !hasEvent(tr, "Resumed") {
			t.Fatalf("got %+v", tr)
		}
		wantStart := t0.Add(time.Hour - 30*time.Second)
		if !tr.State.StepStartedAt.Equal(wantStart) {
			t.Fatalf("step start = %v, want %v", tr.State.StepStartedAt, wantStart)
		}
		if tr.RequeueAfter != 30*time.Second {
			t.Fatalf("requeue = %s, want 30s (the time left before the pause)", tr.RequeueAfter)
		}
	})

	t.Run("pausing a fresh rollout holds it at zero percent", func(t *testing.T) {
		in := input(t0, State{}, s)
		in.Paused = true
		tr := Next(in)
		if tr.State.Phase != PhasePaused || tr.State.StepIndex != NotStarted || tr.CanaryWeight != 0 {
			t.Fatalf("got %+v weight=%d", tr.State, tr.CanaryWeight)
		}
		in.State = tr.State
		in.Paused = false
		in.Now = t0.Add(time.Hour)
		tr = Next(in)
		if tr.State.Phase != PhaseProgressing || tr.State.StepIndex != 0 || tr.CanaryWeight != 10 {
			t.Fatalf("resume got %+v weight=%d", tr.State, tr.CanaryWeight)
		}
	})

	t.Run("a user pause on top of a closed gate keeps the gate", func(t *testing.T) {
		st := State{Phase: PhasePaused, PauseReason: PauseAwaitingApproval, Revision: "v2", StepIndex: 0, PausedAt: ptr(t0)}
		in := input(t0.Add(time.Minute), st, s)
		in.Paused = true
		in.ApprovedStep = 5
		tr := Next(in)
		if tr.State.PauseReason != PauseAwaitingApproval || tr.State.StepIndex != 0 {
			t.Fatalf("gate lost or approval bypassed the pause: %+v", tr.State)
		}
	})

	t.Run("the pause wins over an approval", func(t *testing.T) {
		in := input(t0.Add(time.Hour), progressing(0, t0), s)
		in.Paused = true
		in.ApprovedStep = 9
		if tr := Next(in); tr.State.StepIndex != 0 {
			t.Fatalf("advanced while paused: %+v", tr.State)
		}
	})
}

// TestSimulatedRolloutsKeepTheirInvariants drives the machine the way the
// controller does (run analysis when due, then wake after RequeueAfter) with
// random pass/fail samples and checks properties that must hold for any run.
func TestSimulatedRolloutsKeepTheirInvariants(t *testing.T) {
	s := []Step{
		{Weight: 5, Duration: 30 * time.Second},
		{Weight: 25, Duration: time.Minute},
		{Weight: 60, Duration: time.Minute},
	}
	for seed := int64(0); seed < 300; seed++ {
		rng := rand.New(rand.NewSource(seed))
		failRate := rng.Float64() * 0.6
		cfg := &AnalysisConfig{Interval: 10 * time.Second, InitialDelay: 5 * time.Second, FailureLimit: 3}

		now := t0
		st := State{}
		var lastWeight int32
		terminal := false
		for iter := 0; iter < 2000 && !terminal; iter++ {
			in := Input{Now: now, Revision: "v2", Steps: s, Analysis: cfg, ApprovedStep: -1, State: st}
			if AnalysisDue(in) {
				in.Sample = &Sample{Result: SamplePass}
				if rng.Float64() < failRate {
					in.Sample = &Sample{Result: SampleFail, Summary: "synthetic"}
				}
			}
			tr := Next(in)

			if tr.State.Phase == PhaseProgressing && tr.CanaryWeight < lastWeight {
				t.Fatalf("seed %d: weight decreased %d -> %d while progressing", seed, lastWeight, tr.CanaryWeight)
			}
			if tr.Promoted != (tr.State.Phase == PhaseSucceeded && st.Phase != PhaseSucceeded) {
				t.Fatalf("seed %d: Promoted=%v inconsistent with transition %s -> %s", seed, tr.Promoted, st.Phase, tr.State.Phase)
			}
			if tr.State.Phase == PhaseRolledBack && tr.CanaryWeight != 0 {
				t.Fatalf("seed %d: rollback left %d%% on the canary", seed, tr.CanaryWeight)
			}
			if tr.State.ConsecutiveFailures >= cfg.FailureLimit && tr.State.Phase != PhaseRolledBack {
				t.Fatalf("seed %d: failure limit reached but phase is %s", seed, tr.State.Phase)
			}
			lastWeight = tr.CanaryWeight
			st = tr.State
			terminal = st.Phase.Terminal()
			wake := tr.RequeueAfter
			if wake <= 0 {
				wake = cfg.Interval
			}
			now = now.Add(wake)
		}
		if !terminal {
			t.Fatalf("seed %d: rollout did not terminate (phase %s step %d)", seed, st.Phase, st.StepIndex)
		}
	}
}
