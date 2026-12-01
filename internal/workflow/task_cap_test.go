package workflow

import (
	"context"
	"errors"
	"testing"
)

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
		_, err := e.DispatchInput(t.Context(), w, func(r Run) (string, error) {
			first = r
			wait()
			return r.ID, nil
		})
		done <- err
	}()
	awaitPoll(t, entered)
	submit := func(r Run) (string, error) { return r.ID, nil }
	if id, err := e.DispatchInput(t.Context(), w, submit); id != "" || !errors.Is(err, ErrTaskCapReached) {
		t.Fatalf("concurrent submission = %q, %v", id, err)
	}
	release()
	if err := awaitPoll(t, done); err != nil {
		t.Fatal(err)
	}
	if err := e.Complete(first.ID, Outcome{Status: "succeeded"}); err != nil {
		t.Fatal(err)
	}
	tick(t, e)
	if _, err := e.DispatchInput(t.Context(), w, submit); err != nil {
		t.Fatal(err)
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
