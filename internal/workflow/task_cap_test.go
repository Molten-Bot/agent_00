package workflow

import (
	"context"
	"errors"
	"testing"

	"github.com/Molten-Bot/agent_00/internal/config"
)

func TestWorkflowTaskCapAppliesToCheckObservationRetry(t *testing.T) {
	t.Parallel()
	w := definition("issues")
	w.IncludeBacklog = true
	w.TaskCap = new(1)
	e, items, _ := testEngine(t, w)
	e.Submit = func(_ context.Context, r Run) (string, error) { return r.ID, nil }
	*items = []Item{{Repository: w.Repository, Kind: "issue", Number: 1, Open: true, Labels: []string{"ready"}}}
	tick(t, e)
	runs, err := e.Runs()
	if err != nil || len(runs) != 1 {
		t.Fatal(runs, err)
	}
	original := runs[0]
	if err := e.Complete(original.ID, Outcome{Status: OutcomeChecksPending, PRURL: "https://github.com/acme/repo/pull/42"}); err != nil {
		t.Fatal(err)
	}
	if err := e.SetIssueCheckFailure(original.ID, original.RequestID, "Check query failed", false); err != nil {
		t.Fatal(err)
	}
	*items = append(*items, Item{Repository: w.Repository, Kind: "issue", Number: 2, Open: true, Labels: []string{"ready"}})
	tick(t, e)
	runs, err = e.Runs()
	if err != nil || len(runs) != 2 || runs[1].Item.Number != 2 || runs[1].Status != "running" {
		t.Fatalf("second issue did not take the released slot: %+v, %v", runs, err)
	}
	if err := e.SetIssueCheckFailure(original.ID, original.RequestID, "", true); !errors.Is(err, ErrTaskCapReached) {
		t.Fatalf("retry while workflow is full = %v, want %v", err, ErrTaskCapReached)
	}
	if err := e.Complete(runs[1].ID, Outcome{Status: "succeeded"}); err != nil {
		t.Fatal(err)
	}
	tick(t, e)
	if err := e.SetIssueCheckFailure(original.ID, original.RequestID, "", true); err != nil {
		t.Fatal(err)
	}
	runs, err = e.Runs()
	if err != nil || len(runs) != 1 || runs[0].ID != original.ID || runs[0].RequestID != original.RequestID ||
		runs[0].Status != OutcomeChecksPending || runs[0].LinkedPRURL() != "https://github.com/acme/repo/pull/42" {
		t.Fatalf("retry did not resume the original activation: %+v, %v", runs, err)
	}
}

func TestWorkflowTaskCapDefersMatchingIssues(t *testing.T) {
	t.Parallel()
	w := definition("issues")
	w.IncludeBacklog = true
	other := definition("other")
	other.IncludeBacklog = true
	other.Trigger.Value = "other"
	e, items, _ := testEngine(t, w, other)
	for number := 1; number <= 6; number++ {
		label := "ready"
		if number == 6 {
			label = "other"
		}
		*items = append(*items, Item{Repository: w.Repository, Kind: "issue", Number: number, Open: true, Labels: []string{label}})
	}
	var submitted []Run
	e.Submit = func(_ context.Context, r Run) (string, error) {
		submitted = append(submitted, r)
		return r.ID, nil
	}
	tick(t, e)
	tick(t, e)
	if len(submitted) != 4 || submitted[2].Item.Number != 3 || submitted[3].Workflow.ID != other.ID {
		t.Fatalf("expected three tasks plus one from a separate workflow, got %+v", submitted)
	}

	doc, err := e.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	doc.Workflows[0].TaskCap = new(2)
	if _, err := e.Store.Save(doc); err != nil {
		t.Fatal(err)
	}
	if err := e.Complete(submitted[0].ID, Outcome{Status: "succeeded"}); err != nil {
		t.Fatal(err)
	}
	tick(t, e)
	if len(submitted) != 4 {
		t.Fatal("started another task while at the reduced cap")
	}
	if err := e.Complete(submitted[1].ID, Outcome{Status: "failed"}); err != nil {
		t.Fatal(err)
	}
	tick(t, e)
	tick(t, e)
	if len(submitted) != 5 || submitted[4].Item.Number != 4 {
		t.Fatalf("expected the next deferred issue to start once, got %+v", submitted)
	}
}

func TestWorkflowTaskCapReservesBeforeInputSubmission(t *testing.T) {
	t.Parallel()
	w := definition("input")
	w.Trigger = Trigger{Event: "app.prompt"}
	w.TaskCap = new(1)
	e, _, _ := testEngine(t, w)
	wait, entered, release := blockPoll(t)
	defer release()
	var first Run
	done := make(chan error, 1)
	go func() {
		_, err := e.DispatchInput(t.Context(), w, config.Config{}, func(r Run) (string, error) {
			first = r
			wait()
			return r.ID, nil
		})
		done <- err
	}()
	awaitPoll(t, entered)
	queuedID, err := e.DispatchInput(t.Context(), w, config.Config{Prompt: "Second task"}, func(Run) (string, error) {
		t.Fatal("started second submission before first acquired a worker")
		return "", nil
	})
	if err != nil || queuedID == "" {
		t.Fatalf("queued submission = %q, %v", queuedID, err)
	}
	release()
	if err := awaitPoll(t, done); err != nil {
		t.Fatal(err)
	}
	if err := e.Complete(first.ID, Outcome{Status: "succeeded"}); err != nil {
		t.Fatal(err)
	}
	// Simulate a stop after reserving the queued submission's slot, before
	// the enqueuer binds a worker. The persisted payload can still run.
	if err := e.transaction(func(state *State) error {
		state.Runs[1].Status = "dispatching"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	submitted := 0
	restarted := &Engine{Store: e.Store, StatePath: e.StatePath, Enabled: e.Enabled, Allowed: e.Allowed, Status: e.Status}
	restarted.Submit = func(_ context.Context, run Run) (string, error) {
		submitted++
		if run.InputRequestID() != queuedID || run.Input.Prompt != "Second task" {
			t.Fatalf("queued submission lost identity or payload: %+v", run)
		}
		return queuedID, nil
	}
	tick(t, restarted)
	tick(t, restarted)
	if submitted != 1 {
		t.Fatalf("started queued submission %d times, want once", submitted)
	}
}

func TestWorkflowTaskCapReleasesAbandonedDispatch(t *testing.T) {
	t.Parallel()
	w := definition("issues")
	w.IncludeBacklog = true
	w.TaskCap = new(1)
	e, items, _ := testEngine(t, w)
	*items = []Item{{Repository: w.Repository, Kind: "issue", Number: 1, Open: true, Labels: []string{"ready"}}}
	tick(t, e)
	runs, err := e.Runs()
	if err != nil || len(runs) != 1 {
		t.Fatal(runs, err)
	}
	abandoned := runs[0].ID
	if err := e.transaction(func(s *State) error {
		r := s.run(abandoned)
		r.RequestID, r.Status = "", "dispatching"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	*items = append(*items, Item{Repository: w.Repository, Kind: "issue", Number: 2, Open: true, Labels: []string{"ready"}})
	e.Reconcile = func(string) (string, error) { return "", nil }
	tick(t, e)
	runs, err = e.Runs()
	if err != nil || len(runs) != 1 || runs[0].Item.Number != 2 {
		t.Fatalf("abandoned dispatch blocked next issue or ran again: %+v, %v", runs, err)
	}
}

func TestWorkflowTaskCapRetainsDeferredActionFailure(t *testing.T) {
	t.Parallel()
	w := definition("action")
	w.Trigger = Trigger{Event: ActionFailedEvent, Value: "build.yml"}
	w.IncludeBacklog = true
	w.TaskCap = new(1)
	e, items, count := testEngine(t, w)
	*items = []Item{
		{Repository: w.Repository, Kind: "action", ActionRunID: 1, ActionRunAttempt: 1, ChecksFailed: true},
		{Repository: w.Repository, Kind: "action", ActionRunID: 2, ActionRunAttempt: 1, ChecksFailed: true},
	}
	tick(t, e)
	runs, err := e.Runs()
	if err != nil || len(runs) != 2 || *count != 1 || runs[1].Status != "pending_action" {
		t.Fatalf("expected one running and one queued repair, got %+v, %v", runs, err)
	}
	*items = nil // The failed run can disappear from the polling window while queued.
	tick(t, e)
	if *count != 1 {
		t.Fatal("queued repair started while at cap")
	}
	if err := e.Complete(runs[0].ID, Outcome{Status: "succeeded"}); err != nil {
		t.Fatal(err)
	}
	tick(t, e)
	runs, err = e.Runs()
	if err != nil || len(runs) != 1 || *count != 2 || runs[0].Item.ActionRunID != 2 {
		t.Fatalf("expected queued repair to start, got %+v, %v", runs, err)
	}
}

func TestWorkflowTaskCapValidation(t *testing.T) {
	t.Parallel()
	w := definition("issues")
	hash := w.ExecutionPolicyHash()
	for _, limit := range []int{0, 1, 3, 64, 65} {
		w.TaskCap = &limit
		if err := w.Validate(); (err == nil) != (limit >= 1 && limit <= 64) {
			t.Errorf("cap %d: unexpected validation result %v", limit, err)
		}
		if w.ExecutionPolicyHash() != hash {
			t.Errorf("cap %d changed captured execution policy hash", limit)
		}
	}
}

func TestWorkspaceRetryRebindsAndExpiresOriginalInput(t *testing.T) {
	t.Parallel()
	w := definition("workspace-retry")
	w.Trigger = Trigger{Event: "app.prompt"}
	e, _, _ := testEngine(t, w)
	const requestID = "local-1-000001"
	var activation string
	if _, err := e.DispatchInput(t.Context(), w, config.Config{Prompt: "Keep original submission"}, func(r Run) (string, error) {
		activation = r.ID
		return requestID, e.BindInput(r.ID, requestID, "old-worker")
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.ResumeInputWorkspace(activation, "different-request", "unrelated-worker"); !errors.Is(err, ErrActivationNotFound) {
		t.Fatalf("rebind different request: %v", err)
	}
	restarted := &Engine{Store: e.Store, StatePath: e.StatePath}
	if err := restarted.ResumeInputWorkspace(activation, requestID, "replacement-worker"); err != nil {
		t.Fatal(err)
	}
	runs, err := restarted.Runs()
	if err != nil || len(runs) != 1 || runs[0].InputAttempt != "replacement-worker" || runs[0].RequestID != requestID {
		t.Fatalf("recovered runs = %+v, %v", runs, err)
	}
	if err := restarted.ExpireTask(activation, requestID, "deadline expired", e.now()); err != nil {
		t.Fatal(err)
	}
	runs, err = restarted.Runs()
	if err != nil || (len(runs) != 0 && (runs[0].HasContinuation() || runs[0].Outcome == nil || runs[0].Outcome.Reason != "deadline expired")) {
		t.Fatalf("expired activation retained work: %+v, %v", runs, err)
	}
	if err := restarted.ResumeInputWorkspace(activation, requestID, "late-worker"); !errors.Is(err, ErrActivationNotFound) {
		t.Fatalf("rebind expired activation: %v", err)
	}
}
