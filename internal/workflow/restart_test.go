package workflow

import (
	"context"
	"testing"
	"time"

	"github.com/Molten-Bot/agent_00/internal/restart"
)

func TestRestartDrainMergeReceipt(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"response", "receipt", "storage"} {
		t.Run(stage, func(t *testing.T) {
			w := definition("merge")
			w.Merge.Enabled, w.Merge.RequireApproval = true, false
			e, _, _ := testEngine(t, w)
			e.Drain = &restart.Drain{}
			s, err := e.load()
			if err != nil {
				t.Fatal(err)
			}
			const url = "https://github.com/acme/repo/pull/12"
			s.Runs = []Run{{ID: "activation", RequestID: "task", Workflow: w, Status: "waiting", PRURL: url, Item: Item{Repository: w.Repository, Kind: "app"}}}
			if err := e.save(s); err != nil {
				t.Fatal(err)
			}
			path := e.StatePath
			badPath := t.TempDir()
			reached, release := make(chan struct{}), make(chan struct{})
			barrier := func(at string) {
				if at == stage {
					close(reached)
					<-release
				}
			}
			merges := 0
			e.InspectPR = func(context.Context, string, string) (Item, error) {
				return Item{Open: true, HeadSHA: "head", ChecksPassed: true}, nil
			}
			e.Merge = func(context.Context, Run) error { merges++; barrier("response"); return nil }
			e.InspectPRState = func(context.Context, string, string) (Item, error) {
				if merges > 0 {
					if stage == "storage" && e.StatePath == path {
						e.StatePath = badPath
						barrier("storage")
					} else {
						barrier("receipt")
					}
					return Item{Merged: true, MergedAt: time.Now()}, nil
				}
				return Item{Open: true, HeadSHA: "head", ChecksPassed: true}, nil
			}
			result := make(chan error, 1)
			go func() { result <- e.Tick(t.Context()) }()
			select {
			case <-reached:
			case err := <-result:
				t.Fatalf("missed barrier: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("timeout")
			}
			e.Drain.Set(true)
			v := e.Drain.Status()
			close(release)
			err = <-result
			if stage == "storage" {
				if err == nil || e.Drain.Status().Safe || e.Drain.Status().Blockers["merge_receipt"] != 1 {
					t.Fatalf("checkpoint failure: %v %+v", err, e.Drain.Status())
				}
				e.StatePath = path
				e.Drain.Set(false)
				tick(t, e)
				e.Drain.Set(true)
			} else if err != nil {
				t.Fatal(err)
			}
			if v.Safe || v.Blockers["workflow"] != 1 || !e.Drain.Status().Safe {
				t.Fatalf("during %+v after %+v", v, e.Drain.Status())
			}
			restarted := &Engine{Store: e.Store, StatePath: e.StatePath, Enabled: e.Enabled, Allowed: e.Allowed, Fetch: e.Fetch, Merge: e.Merge}
			tick(t, restarted)
			state, err := restarted.load()
			if err != nil || merges != 1 || len(state.Runs) != 0 || len(state.AppMerges) != 1 || state.AppMerges["task"].PRURL != url {
				t.Fatalf("merges %d receipts %+v runs %d err %v", merges, state.AppMerges, len(state.Runs), err)
			}
		})
	}
}

func TestRestartDrainPreservesDueSchedule(t *testing.T) {
	t.Parallel()
	e, _, submitted := testEngine(t, scheduledDefinition())
	e.Drain = &restart.Drain{}
	now := time.Now()
	e.Now = func() time.Time { return now }
	tick(t, e)
	now = now.Add(24 * time.Hour)
	e.Drain.Set(true)
	tick(t, e)
	if *submitted != 0 || !e.Drain.Status().Safe {
		t.Fatal("drained schedule dispatched or blocked readiness")
	}
	e.Drain.Set(false)
	tick(t, e)
	if *submitted != 1 {
		t.Fatalf("scheduled submissions after cancellation = %d", *submitted)
	}
}

func TestRestartDrainWorkerOutcome(t *testing.T) {
	t.Parallel()
	w := definition("review")
	e, _, _ := testEngine(t, w)
	e.Drain = &restart.Drain{}
	e.MemoryPressure = func() bool { return true }
	s, err := e.load()
	if err != nil {
		t.Fatal(err)
	}
	s.Runs = []Run{{ID: "activation", RequestID: "task", Workflow: w, Status: "running"}}
	if err := e.save(s); err != nil {
		t.Fatal(err)
	}
	workerDone := e.Drain.Begin("worker")
	e.Drain.Set(true)
	path := e.StatePath
	e.StatePath = t.TempDir()
	outcome := Outcome{Status: "succeeded", ReviewReceipt: fixtureRunReviewReceipt(s.Runs[0], "https://github.com/acme/repo/pull/12")}
	if err := e.Complete("activation", outcome); err == nil {
		t.Fatal("expected journal failure")
	}
	workerDone()
	if v := e.Drain.Status(); v.Safe || v.Blockers["workflow_outcome"] != 1 {
		t.Fatalf("lost worker outcome: %+v", v)
	}
	e.Drain.Set(false)
	if err := e.Tick(t.Context()); err == nil {
		t.Fatal("expected retry failure")
	}
	e.StatePath = path
	if err := e.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.Drain.Set(true)
	s, err = e.load()
	if err != nil {
		t.Fatal(err)
	}
	if !e.Drain.Status().Safe || s.Runs[0].Outcome == nil || s.Runs[0].Outcome.ReviewReceipt == nil {
		t.Fatalf("receipt not checkpointed: %+v %+v", e.Drain.Status(), s.Runs[0].Outcome)
	}
}
