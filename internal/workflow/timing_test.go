package workflow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Molten-Bot/agent_00/internal/githubutil"
	"github.com/Molten-Bot/agent_00/internal/tasktiming"
)

func TestWorkflowTimingPersistsCheckWaitThroughRestartAndMerge(t *testing.T) {
	t.Parallel()
	w := definition("delivery")
	w.IncludeBacklog = true
	w.ReviewCycles = 1
	w.Merge.Enabled = true
	w.Merge.RequireApproval = false
	e, items, _ := testEngine(t, w)
	*items = []Item{{Repository: w.Repository, Kind: "issue", Number: 7, Open: true, Labels: []string{"ready"}}}
	start := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	now := start
	e.Now = func() time.Time { return now }
	var timing, aggregate strings.Builder
	e.TimingLog = func(format string, args ...any) { fmt.Fprintf(&timing, format+"\n", args...) }
	e.Logf = func(format string, args ...any) { fmt.Fprintf(&aggregate, format+"\n", args...) }
	checksPassed := false

	e.Merge = func(context.Context, Run) error {
		now = now.Add(3 * time.Second)
		return nil
	}

	tick(t, e)
	runs, err := e.Runs()
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs = %+v, err = %v", runs, err)
	}
	now = start.Add(10 * time.Second)
	prURL := "https://github.com/acme/repo/pull/7"
	if err := e.Complete(runs[0].ID, Outcome{
		Status: "succeeded", PRURL: prURL, TimingAttempt: "worker-attempt", ReviewReceipt: fixtureRunReviewReceipt(runs[0], prURL),
	}); err != nil {
		t.Fatal(err)
	}
	e.InspectPR = func(context.Context, string, string) (Item, error) {
		return Item{Open: true, ChecksPassed: checksPassed, HeadSHA: fixtureRunReviewReceipt(runs[0], prURL).Head}, nil
	}
	tick(t, e)

	// A fresh engine has only the saved workflow state and the same clock.
	restarted := &Engine{Store: e.Store, StatePath: e.StatePath, Enabled: e.Enabled, Allowed: e.Allowed,
		Now: e.Now, Fetch: e.Fetch, Status: e.Status, InspectPR: e.InspectPR, Merge: e.Merge, TimingLog: e.TimingLog, Logf: e.Logf}
	now = start.Add(30 * time.Second)
	tick(t, restarted)
	now = start.Add(60 * time.Second)
	checksPassed = true
	tick(t, restarted)

	spans, err := tasktiming.Read(t.Context(), strings.NewReader(timing.String()), "task")
	if err != nil || len(spans) != 3 {
		t.Fatalf("timeline = %+v, err = %v\n%s\n%s", spans, err, timing.String(), aggregate.String())
	}
	for i, want := range []struct {
		stage tasktiming.Stage
		ms    int64
	}{{tasktiming.Checks, 50000}, {tasktiming.Merge, 3000}, {tasktiming.WorkflowTotal, 63000}} {
		span := spans[i]
		if span.Stage != want.stage || span.WallMS == nil || *span.WallMS != want.ms || span.Attempt != "worker-attempt" || span.AgentMS != nil {
			t.Fatalf("timing mismatch for %s:\n%s", want.stage, timing.String())
		}
	}
	if total := spans[2]; total.EndedAt == nil || !total.EndedAt.Equal(now) {
		t.Fatalf("workflow total did not end at coordinator merge completion:\n%s", timing.String())
	}
	if !strings.Contains(aggregate.String(), "status=merged reason=merged duration_ms=63000") {
		t.Fatalf("aggregate timing mismatch:\n%s", aggregate.String())
	}
	for _, private := range []string{"acme/repo", "fixture-head", prURL, w.Task.Instructions} {
		if private != "" && strings.Contains(timing.String(), private) {
			t.Fatalf("timing leaked task data:\n%s", timing.String())
		}
	}
}

func TestObserveIssueMergeClosesWaitBeforeRetiringActivation(t *testing.T) {
	t.Parallel()
	w := definition("delivery")
	e, _, _ := testEngine(t, w)
	start := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	mergedAt := start.Add(10 * time.Second)
	e.Now = func() time.Time { return mergedAt.Add(time.Minute) }
	const prURL = "https://github.com/acme/repo/pull/7"
	wait := tasktiming.Start("worker-attempt", "wait", tasktiming.Checks, start)
	state, err := e.load()
	if err != nil {
		t.Fatal(err)
	}
	state.Runs = []Run{{ID: "activation", RequestID: "task", Status: "waiting", Workflow: w,
		Item: Item{Repository: w.Repository, Kind: "issue", Number: 7}, PRURL: prURL, TimingWait: &wait}}
	if err := e.save(state); err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	var closed int
	e.TimingLog = func(format string, args ...any) {
		line := fmt.Sprintf(format, args...)
		if strings.Contains(line, " span=wait ") {
			closed++
			persisted, err := e.load()
			if err != nil {
				t.Fatal(err)
			}
			if r := persisted.run("activation"); r == nil || r.TimingWait == nil || r.TimingWait.ID != wait.ID {
				t.Fatal("activation lost its persisted wait before the completion was logged")
			}
		}
		fmt.Fprintln(&log, line)
	}
	for range 2 {
		if err := e.ObserveIssueMerge("activation", "task", prURL, mergedAt); err != nil {
			t.Fatal(err)
		}
	}
	if runs, err := e.Runs(); err != nil || len(runs) != 0 {
		t.Fatalf("runs after merge = %+v, err = %v", runs, err)
	}
	spans, err := tasktiming.Read(t.Context(), strings.NewReader(log.String()), "task")
	if err != nil || closed != 1 || len(spans) == 0 || spans[0].ID != wait.ID || spans[0].EndedAt == nil ||
		!spans[0].EndedAt.Equal(mergedAt) || spans[0].WallMS == nil || *spans[0].WallMS != 10000 {
		t.Fatalf("timing after observed merge = %+v, closed = %d, err = %v\n%s", spans, closed, err, log.String())
	}
}

func TestFailedWorkflowTimingUsesCompletionAndKeepsUnknownStart(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	for _, restoreWithoutStart := range []bool{false, true} {
		w := definition("delivery")
		engine, _, _ := testEngine(t, w)
		engine.Now = func() time.Time { return start.Add(time.Hour) }
		run := Run{ID: "activation", RequestID: "task", Status: "running", Workflow: w,
			StartedAt: &start, Outcome: &Outcome{Status: "failed", CompletedAt: start.Add(4 * time.Second)}}
		if restoreWithoutStart {
			run.StartedAt = nil
		}
		var log strings.Builder
		engine.TimingLog = func(format string, args ...any) { fmt.Fprintf(&log, format+"\n", args...) }
		state, err := engine.load()
		if err != nil {
			t.Fatal(err)
		}
		state.Runs = []Run{run}
		if err := engine.save(state); err != nil {
			t.Fatal(err)
		}
		tick(t, engine)
		totals, err := tasktiming.Read(t.Context(), strings.NewReader(log.String()), "task")
		if err != nil || len(totals) != 1 || totals[0].EndedAt == nil || !run.Outcome.CompletedAt.Equal(*totals[0].EndedAt) {
			t.Fatalf("failure timing = %+v, err = %v\n%s", totals, err, log.String())
		}
		if restoreWithoutStart {
			if totals[0].StartedAt != nil || totals[0].WallMS != nil {
				t.Fatalf("missing start was replaced with inferred values:\n%s", log.String())
			}
		} else if totals[0].WallMS == nil || *totals[0].WallMS != 4000 {
			t.Fatalf("failed duration did not use completion:\n%s", log.String())
		}
	}
}

func TestWorkflowTotalIncludesSameTickFailedPRInspection(t *testing.T) {
	t.Parallel()
	w := definition("delivery")
	e, _, _ := testEngine(t, w)
	start := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	now := start.Add(time.Minute)
	e.Now = func() time.Time { return now }
	e.InspectPRState = func(context.Context, string, string) (Item, error) {
		now = now.Add(3 * time.Second)
		return Item{Open: true}, nil
	}
	var log strings.Builder
	e.TimingLog = func(format string, args ...any) { fmt.Fprintf(&log, format+"\n", args...) }
	state, err := e.load()
	if err != nil {
		t.Fatal(err)
	}
	state.Runs = []Run{{ID: "activation", RequestID: "task", Status: "running", Workflow: w,
		Item: Item{Kind: "pr", Repository: w.Repository}, StartedAt: &start, Outcome: &Outcome{
			Status: "failed", CompletedAt: start.Add(time.Second), PRURL: "https://github.com/acme/repo/pull/7",
		}}}
	if err := e.save(state); err != nil {
		t.Fatal(err)
	}
	tick(t, e)
	spans, err := tasktiming.Read(t.Context(), strings.NewReader(log.String()), "task")
	if err != nil || len(spans) != 1 || spans[0].Stage != tasktiming.WorkflowTotal ||
		spans[0].WallMS == nil || *spans[0].WallMS != 63000 {
		t.Fatalf("total should include the coordinator inspection: %+v, err = %v", spans, err)
	}
}

func TestWorkflowTotalIncludesWaitBeforePullRequestCloses(t *testing.T) {
	t.Parallel()
	w := definition("delivery")
	w.Merge.Enabled = true
	e, _, _ := testEngine(t, w)
	start := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	now := start.Add(10 * time.Second)
	e.Now = func() time.Time { return now }
	var timing, aggregate strings.Builder
	e.TimingLog = func(format string, args ...any) { fmt.Fprintf(&timing, format+"\n", args...) }
	e.Logf = func(format string, args ...any) { fmt.Fprintf(&aggregate, format+"\n", args...) }
	open := true
	e.InspectPR = func(context.Context, string, string) (Item, error) { return Item{Open: open}, nil }
	state, err := e.load()
	if err != nil {
		t.Fatal(err)
	}
	state.Runs = []Run{{ID: "activation", RequestID: "task", Status: "running", Workflow: w,
		Item: Item{Kind: "pr", Repository: w.Repository}, StartedAt: &start, Outcome: &Outcome{
			Status: "succeeded", CompletedAt: now, PRURL: "https://github.com/acme/repo/pull/7",
		}}}
	if err := e.save(state); err != nil {
		t.Fatal(err)
	}
	tick(t, e)
	if strings.Contains(timing.String(), "stage=workflow_total") {
		t.Fatalf("workflow total was emitted while checks were pending:\n%s", timing.String())
	}
	now = start.Add(time.Minute)
	open = false
	tick(t, e)
	spans, err := tasktiming.Read(t.Context(), strings.NewReader(timing.String()), "task")
	if err != nil || len(spans) != 2 || spans[0].Stage != tasktiming.Checks || spans[1].Stage != tasktiming.WorkflowTotal ||
		spans[0].EndedAt == nil || !spans[0].EndedAt.Equal(now) || spans[1].EndedAt == nil || !spans[1].EndedAt.Equal(now) ||
		spans[1].WallMS == nil || *spans[1].WallMS != 60000 ||
		!strings.Contains(aggregate.String(), "status=completed reason=completed duration_ms=60000") {
		t.Fatalf("terminal total and check wait disagree: %+v, err = %v\n%s\n%s", spans, err, timing.String(), aggregate.String())
	}
}

func TestWorkflowRetryClosesWaitAtQueueAcceptance(t *testing.T) {
	t.Parallel()
	for _, sequence := range []struct {
		name        string
		tickOffset  time.Duration
		reloadFirst bool
		legacy      bool
		saveFails   bool
		quota       bool
		savedQuota  bool
	}{
		{name: "tick before acceptance", tickOffset: -7 * time.Second},
		{name: "quota poll between acceptance timestamp and journal update", tickOffset: -7 * time.Second, reloadFirst: true, quota: true},
		{name: "renewed quota with saved GitHub wait", reloadFirst: true, quota: true, savedQuota: true},
		{name: "acceptance before tick"},
		{name: "reload before acceptance", reloadFirst: true},
		{name: "legacy outcome observed before acceptance", tickOffset: -7 * time.Second, reloadFirst: true, legacy: true},
		{name: "legacy outcome observed after acceptance timestamp", tickOffset: 17 * time.Second, reloadFirst: true, legacy: true},
		{name: "legacy acceptance save fails before tick", legacy: true, saveFails: true},
	} {
		t.Run(sequence.name, func(t *testing.T) {
			w := definition("delivery")
			e, _, _ := testEngine(t, w)
			const id, requestID, priorAttempt, retryAttempt = "activation", "task", "prior", "retry"
			acceptedAt := time.Date(2026, 12, 1, 14, 21, 52, 0, time.UTC)
			handoff := acceptedAt.Add(-12 * time.Second)
			now := handoff
			waitStart := handoff
			waitStage := tasktiming.Checks
			e.Now = func() time.Time { return now }
			var log strings.Builder
			e.TimingLog = func(format string, args ...any) { fmt.Fprintf(&log, format+"\n", args...) }
			state, err := e.load()
			if err != nil {
				t.Fatal(err)
			}
			state.Runs = []Run{{ID: id, RequestID: requestID, Status: "running", Workflow: w}}
			pending := Outcome{Status: OutcomeChecksPending, TimingAttempt: priorAttempt, PRURL: "https://github.com/acme/repo/pull/7"}
			if sequence.legacy {
				// Older workers persisted the pending outcome without CompletedAt.
				state.Runs[0].Outcome = &pending
			}
			if sequence.savedQuota {
				// Older coordinators recorded GitHub quota as a separate wait.
				waitStage = tasktiming.GitHub
				wait := tasktiming.Start(priorAttempt, "quota-wait", waitStage, waitStart)
				r := &state.Runs[0]
				pending.CompletedAt = handoff
				r.Status, r.PRURL, r.Outcome = OutcomeChecksPending, pending.PRURL, &pending
				r.TimingWait, r.GitHubRetryAt = &wait, acceptedAt
				wait.Write(e.TimingLog, requestID)
			}
			if err := e.save(state); err != nil {
				t.Fatal(err)
			}
			if !sequence.legacy && !sequence.savedQuota {
				if err := e.Complete(id, pending); err != nil {
					t.Fatal(err)
				}
			}
			if sequence.tickOffset != 0 {
				now = acceptedAt.Add(sequence.tickOffset)
				tick(t, e)
			}
			if sequence.legacy {
				waitStart = time.Time{}
				if sequence.tickOffset < 0 {
					waitStart = now
				}
			}
			if sequence.reloadFirst {
				e = &Engine{Store: e.Store, StatePath: e.StatePath, Enabled: e.Enabled, Allowed: e.Allowed,
					Now: e.Now, Fetch: e.Fetch, Status: e.Status, TimingLog: e.TimingLog}
			}

			now = acceptedAt.Add(max(0, sequence.tickOffset))
			if sequence.quota {
				now = acceptedAt.Add(10 * time.Second)
				quota := &githubutil.RateLimitError{RetryAt: acceptedAt.Add(20 * time.Second)}
				e.InspectPRState = func(context.Context, string, string) (Item, error) {
					return Item{}, quota
				}
				if err := e.Tick(t.Context()); !errors.Is(err, quota) {
					t.Fatalf("expected quota error, got %v", err)
				}
				state, err := e.load()
				if err != nil {
					t.Fatal(err)
				}
				if run := state.run(id); run == nil || !run.GitHubRetryAt.Equal(quota.RetryAt) {
					t.Fatalf("quota retry deadline not persisted: %+v", run)
				}
			}
			ctx := tasktiming.WithRecorder(t.Context(), requestID, retryAttempt, e.now, e.TimingLog)
			if sequence.saveFails {
				statePath, blockedPath := e.StatePath, t.TempDir()
				logTiming := e.TimingLog
				e.TimingLog = func(format string, args ...any) {
					logTiming(format, args...)
					// Fail the save after the finish has reached the timing log.
					e.StatePath = blockedPath
				}
				err := e.AcceptTimingAttempt(id, requestID, retryAttempt, acceptedAt)
				e.StatePath, e.TimingLog = statePath, logTiming
				if err == nil || !strings.Contains(err.Error(), "replace workflow file") {
					t.Fatalf("expected journal save failure, got %v", err)
				}
			} else {
				for range 2 {
					if err := e.AcceptTimingAttempt(id, requestID, retryAttempt, acceptedAt); err != nil {
						t.Fatal(err)
					}
				}
			}
			tasktiming.Accepted(ctx, acceptedAt, time.Time{})
			now = acceptedAt.Add(17 * time.Second)
			tick(t, e)
			checkHandoff := func(wantSpans, wantFinishes int) []tasktiming.Span {
				t.Helper()
				spans, err := tasktiming.Read(t.Context(), strings.NewReader(log.String()), requestID)
				if err != nil || len(spans) != wantSpans || spans[0].Attempt != priorAttempt || spans[0].Stage != waitStage ||
					spans[0].EndedAt == nil || !spans[0].EndedAt.Equal(acceptedAt) ||
					spans[1].Stage != tasktiming.Queue || spans[1].Attempt != retryAttempt ||
					spans[1].StartedAt == nil || !spans[1].StartedAt.Equal(*spans[0].EndedAt) {
					t.Fatalf("retry did not join prior wait: %+v, err = %v\n%s", spans, err, log.String())
				}
				startField := "unknown"
				if waitStart.IsZero() {
					if spans[0].StartedAt != nil || spans[0].WallMS != nil {
						t.Fatalf("late observation should leave the legacy start and duration unknown:\n%s", log.String())
					}
				} else {
					startField = waitStart.Format(time.RFC3339)
					if spans[0].StartedAt == nil || !spans[0].StartedAt.Equal(waitStart) ||
						spans[0].WallMS == nil || *spans[0].WallMS != acceptedAt.Sub(waitStart).Milliseconds() {
						t.Fatalf("wait start or duration mismatch:\n%s", log.String())
					}
				}
				if strings.Count(log.String(), "attempt=prior span="+spans[0].ID+" stage="+string(waitStage)+" started_at="+
					startField+" ended_at="+acceptedAt.Format(time.RFC3339)) != wantFinishes {
					t.Fatalf("expected %d prior wait finish records:\n%s", wantFinishes, log.String())
				}
				return spans
			}
			checkHandoff(2, 1)

			now = now.Add(3 * time.Second)
			tasktiming.Set(ctx, "")
			if err := e.Complete(id, Outcome{Status: OutcomeChecksPending, TimingAttempt: retryAttempt, TimingAcceptedAt: acceptedAt}); err != nil {
				t.Fatal(err)
			}
			tick(t, e)
			tick(t, e)
			wantFinishes := 1
			if sequence.saveFails {
				wantFinishes = 2 // Replay logs another finish for the same span.
			}
			wait := checkHandoff(3, wantFinishes)[2]
			if wait.Attempt != retryAttempt || wait.Stage != tasktiming.Checks ||
				wait.StartedAt == nil || !wait.StartedAt.Equal(now) || wait.EndedAt != nil {
				t.Fatalf("new wait did not join retry timeline: %+v\n%s", wait, log.String())
			}
		})
	}
}

func TestWorkflowOperatorMergeKeepsCheckWaitFinish(t *testing.T) {
	t.Parallel()
	w := definition("delivery")
	e, _, _ := testEngine(t, w)
	const id, requestID, priorAttempt, retryAttempt = "activation", "task", "prior", "retry"
	handoff := time.Date(2026, 12, 1, 14, 21, 40, 0, time.UTC)
	mergedAt := handoff.Add(5 * time.Second)
	acceptedAt := handoff.Add(12 * time.Second)
	now := handoff
	e.Now = func() time.Time { return now }
	var log strings.Builder
	e.TimingLog = func(format string, args ...any) { fmt.Fprintf(&log, format+"\n", args...) }
	state, err := e.load()
	if err != nil {
		t.Fatal(err)
	}
	state.Runs = []Run{{ID: id, RequestID: requestID, Status: "running", Workflow: w,
		Item: Item{Kind: "issue", Repository: w.Repository, Number: 7}}}
	if err := e.save(state); err != nil {
		t.Fatal(err)
	}
	const prURL = "https://github.com/acme/repo/pull/7"
	if err := e.Complete(id, Outcome{Status: OutcomeChecksPending, TimingAttempt: priorAttempt, PRURL: prURL}); err != nil {
		t.Fatal(err)
	}
	tick(t, e)

	now = acceptedAt.Add(time.Second)
	e.InspectPRState = func(context.Context, string, string) (Item, error) {
		return Item{Merged: true, MergedAt: mergedAt}, nil
	}
	// Retain the observed merge checkpoint while writing the issue claim fails.
	claimErr := errors.New("issue claim unavailable")
	e.RecordIssueMerge = func(Run, Item, bool) error { return claimErr }
	if err := e.Tick(t.Context()); !errors.Is(err, claimErr) {
		t.Fatalf("expected issue claim write error, got %v", err)
	}
	if err := e.AcceptTimingAttempt(id, requestID, retryAttempt, acceptedAt); err != nil {
		t.Fatal(err)
	}
	if err := e.Complete(id, Outcome{Status: OutcomeAlreadyMerged, TimingAttempt: retryAttempt, TimingAcceptedAt: acceptedAt, PRURL: prURL}); err != nil {
		t.Fatal(err)
	}
	e.RecordIssueMerge = nil
	tick(t, e)
	spans, err := tasktiming.Read(t.Context(), strings.NewReader(log.String()), requestID)
	if err != nil || len(spans) == 0 || spans[0].Stage != tasktiming.Checks || spans[0].Attempt != priorAttempt ||
		spans[0].EndedAt == nil || !spans[0].EndedAt.Equal(mergedAt) || spans[0].WallMS == nil || *spans[0].WallMS != 5000 ||
		strings.Count(log.String(), " stage=ci_wait ") != 2 {
		t.Fatalf("late retry rewrote the wait closed at merge: %+v, err = %v\n%s", spans, err, log.String())
	}
}

func TestWorkflowLateRetryKeepsFinalizedMergeWait(t *testing.T) {
	t.Parallel()
	w := definition("delivery")
	e, _, _ := testEngine(t, w)
	const id, requestID, priorAttempt, retryAttempt = "activation", "task", "prior", "retry"
	const prURL = "https://github.com/acme/repo/pull/7"
	handoff := time.Date(2026, 12, 1, 14, 21, 40, 0, time.UTC)
	mergedAt := handoff.Add(5 * time.Second)
	acceptedAt := handoff.Add(12 * time.Second)
	now := handoff
	e.Now = func() time.Time { return now }
	var log strings.Builder
	e.TimingLog = func(format string, args ...any) { fmt.Fprintf(&log, format+"\n", args...) }
	state, err := e.load()
	if err != nil {
		t.Fatal(err)
	}
	state.Runs = []Run{{ID: id, RequestID: requestID, Status: "running", Workflow: w,
		Item: Item{Kind: "issue", Repository: w.Repository, Number: 7}}}
	if err := e.save(state); err != nil {
		t.Fatal(err)
	}
	if err := e.Complete(id, Outcome{Status: OutcomeChecksPending, TimingAttempt: priorAttempt, PRURL: prURL}); err != nil {
		t.Fatal(err)
	}
	tick(t, e)
	e.InspectPRState = func(context.Context, string, string) (Item, error) {
		return Item{Merged: true, MergedAt: mergedAt}, nil
	}
	var finalized Run
	e.RecordMerge = func(r Run, _ time.Time) error {
		finalized = r
		return nil
	}
	now = acceptedAt.Add(time.Second)
	tick(t, e)
	if finalized.Status != "merged" || finalized.ObservedMerge != nil || finalized.TimingWait != nil ||
		finalized.Outcome == nil || finalized.Outcome.Status != OutcomeChecksPending {
		t.Fatalf("unexpected final reconciliation: %+v", finalized)
	}
	// Current journals retire merged runs. Exercise acceptance against a
	// journal that still contains the finalized run and its prior outcome.
	state.Runs = []Run{finalized}
	if err := writeAtomic(e.StatePath, state); err != nil {
		t.Fatal(err)
	}
	if err := e.AcceptTimingAttempt(id, requestID, retryAttempt, acceptedAt); err != nil {
		t.Fatal(err)
	}
	if err := e.Complete(id, Outcome{Status: OutcomeAlreadyMerged, TimingAttempt: retryAttempt, TimingAcceptedAt: acceptedAt, PRURL: prURL}); err != nil {
		t.Fatal(err)
	}
	runs, err := e.Runs()
	if err != nil || len(runs) != 1 || runs[0].Status != "merged" {
		t.Fatalf("late completion changed finalized merge: %+v, err = %v", runs, err)
	}
	spans, err := tasktiming.Read(t.Context(), strings.NewReader(log.String()), requestID)
	if err != nil || len(spans) == 0 || spans[0].Stage != tasktiming.Checks || spans[0].Attempt != priorAttempt ||
		spans[0].EndedAt == nil || !spans[0].EndedAt.Equal(mergedAt) || spans[0].WallMS == nil || *spans[0].WallMS != 5000 ||
		strings.Count(log.String(), " stage=ci_wait ") != 2 {
		t.Fatalf("late retry rewrote the finalized wait: %+v, err = %v\n%s", spans, err, log.String())
	}
}

func TestSameTaskRetryKeepsTimingAndCapturedPolicy(t *testing.T) {
	t.Parallel()
	w := definition("delivery")
	w.Merge.Enabled = true
	w.ReviewCycles = 1
	e, _, _ := testEngine(t, w)
	start := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	now := start.Add(10 * time.Second)
	e.Now = func() time.Time { return now }
	var log strings.Builder
	e.TimingLog = func(format string, args ...any) { fmt.Fprintf(&log, format+"\n", args...) }
	item := Item{Repository: w.Repository, Kind: "issue", Number: 7}
	wait := tasktiming.Start("first-attempt", "wait", tasktiming.WorkflowWait, start.Add(3*time.Second))
	wait.Write(e.TimingLog, "task")
	state, err := e.load()
	if err != nil {
		t.Fatal(err)
	}
	captured := ExecutionPolicy{ReviewCycles: 1}
	state.Runs = []Run{{ID: "first", RequestID: "task", Status: awaitingReview, Workflow: w, Item: item,
		Execution: &captured, StartedAt: &start, TimingWait: &wait}}
	if err := e.save(state); err != nil {
		t.Fatal(err)
	}
	id, err := e.DispatchRetry(t.Context(), w.ID, w.ExecutionPolicyHash(), "first", item, &captured, func(retry Run) (string, error) {
		if retry.ID == "" || retry.ReviewPolicy().ReviewCycles != captured.ReviewCycles || !retry.StartedAt.Equal(start) {
			t.Fatalf("retry lost original duration boundary or captured execution policy: %+v", retry)
		}
		if err := e.AcceptTimingAttempt(retry.ID, "task", "second-attempt", now); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Second)
		return "task", nil
	})
	if err != nil || id != "task" {
		t.Fatalf("retry = %q, %v", id, err)
	}
	spans, err := tasktiming.Read(t.Context(), strings.NewReader(log.String()), id)
	if err != nil || len(spans) != 1 || spans[0].Attempt != "first-attempt" || spans[0].WallMS == nil || *spans[0].WallMS != 7000 {
		t.Fatalf("prior attempt history = %+v, err = %v\n%s", spans, err, log.String())
	}
}

func TestFastWorkflowRetryClosesPriorWaitAtAcceptance(t *testing.T) {
	t.Parallel()
	for _, completeBeforeSubmission := range []bool{true, false} {
		t.Run(fmt.Sprintf("completeBeforeSubmission=%t", completeBeforeSubmission), func(t *testing.T) {
			w := definition("delivery")
			w.Merge.Enabled = true
			e, _, _ := testEngine(t, w)
			start := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
			acceptedAt := start.Add(10 * time.Second)
			now := acceptedAt
			e.Now = func() time.Time { return now }
			var log strings.Builder
			e.TimingLog = func(format string, args ...any) { fmt.Fprintf(&log, format+"\n", args...) }
			item := Item{Repository: w.Repository, Kind: "issue", Number: 7}
			wait := tasktiming.Start("first-attempt", "wait", tasktiming.WorkflowWait, start)
			wait.Write(e.TimingLog, "task")
			state, err := e.load()
			if err != nil {
				t.Fatal(err)
			}
			state.Runs = []Run{{ID: "first", RequestID: "task", Status: awaitingReview, Workflow: w, Item: item,
				StartedAt: &start, TimingWait: &wait}}
			if err := e.save(state); err != nil {
				t.Fatal(err)
			}
			var retryID string
			complete := func() {
				now = now.Add(time.Second)
				if err := e.Complete(retryID, Outcome{Status: "succeeded", TimingAttempt: "second-attempt", TimingAcceptedAt: acceptedAt}); err != nil {
					t.Fatal(err)
				}
			}
			requestID, err := e.DispatchRetry(t.Context(), w.ID, w.ExecutionPolicyHash(), "first", item, nil, func(retry Run) (string, error) {
				retryID = retry.ID
				if completeBeforeSubmission {
					complete()
				}
				now = now.Add(time.Second)
				return "task", nil
			})
			if err != nil || requestID != "task" {
				t.Fatalf("retry = %q, %v", requestID, err)
			}
			if !completeBeforeSubmission {
				now = now.Add(time.Second)
				tick(t, e)
				state, err := e.load()
				if err != nil {
					t.Fatal(err)
				}
				if r := state.run(retryID); state.run("first") != nil || r == nil || r.TimingWait == nil || r.TimingWait.ID != wait.ID {
					t.Fatalf("retry did not retain the prior wait across polling: %+v", state.Runs)
				}
				complete()
			}
			spans, err := tasktiming.Read(t.Context(), strings.NewReader(log.String()), requestID)
			if err != nil || len(spans) != 1 || spans[0].ID != wait.ID || spans[0].Attempt != wait.Attempt ||
				spans[0].EndedAt == nil || !spans[0].EndedAt.Equal(acceptedAt) || spans[0].WallMS == nil || *spans[0].WallMS != 10000 {
				t.Fatalf("prior wait did not close at retry acceptance: %+v, err = %v\n%s", spans, err, log.String())
			}
		})
	}
}
