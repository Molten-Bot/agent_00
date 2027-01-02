package main

import (
	"context"
	"testing"

	"github.com/Molten-Bot/agent_00/internal/gitsigning"
	"github.com/Molten-Bot/agent_00/internal/restart"
)

func TestRestartDrainAtWorkerAdmission(t *testing.T) {
	t.Parallel()
	d := &restart.Drain{}
	reached, resume := make(chan struct{}), make(chan struct{})
	result := make(chan func(), 1)
	released := false
	acquire := func() (func(), error) {
		close(reached)
		<-resume
		return func() { released = true }, nil
	}
	go func() {
		a := prepareLocalTaskAdmission(t.Context(), nil,
			func(context.Context) (*gitsigning.Snapshot, error) { return &gitsigning.Snapshot{}, nil },
			func(_ context.Context, s *gitsigning.Snapshot) (*gitsigning.Snapshot, bool, error) {
				return s, true, nil
			},
			acquire)
		result <- a.startWorker(d)
	}()
	<-reached
	d.Set(true)
	close(resume)
	if done := <-result; done != nil || !released || !d.Status().Safe {
		t.Fatal("worker crossed drain")
	}
	d.Set(false)
	done := (localTaskAdmission{}).startWorker(d)
	if done == nil {
		t.Fatal("worker failed to resume")
	}
	d.Set(true)
	if v := d.Status(); v.Safe || v.Blockers["worker"] != 1 {
		t.Fatal(v)
	}
	done()
	if !d.Status().Safe {
		t.Fatal("worker never drained")
	}
}
