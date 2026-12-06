// Package diagnostic records typed observations made by the harness itself.
package diagnostic

import (
	"context"
	"errors"
	"os/exec"
	"slices"
	"sync"
	"time"
)

type Event struct {
	Attempt      int    `json:"attempt"`
	Stage        string `json:"stage"`
	Operation    string `json:"operation"`
	Outcome      string `json:"outcome"`
	Runtime      string `json:"runtime,omitempty"`
	Milliseconds *int64 `json:"elapsedMs"`
}
type Events []Event
type contextKey struct{}
type recorder struct {
	mu     sync.Mutex
	events *Events
}

func WithEvents(ctx context.Context, events *Events) context.Context {
	return context.WithValue(ctx, contextKey{}, &recorder{events: events})
}
func Snapshot(ctx context.Context) Events {
	r, _ := ctx.Value(contextKey{}).(*recorder)
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(*r.events)
}
func record(ctx context.Context, e Event) {
	r, _ := ctx.Value(contextKey{}).(*recorder)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(*r.events) >= 32 {
		return
	}
	e.Attempt = 1
	for _, previous := range *r.events {
		if previous.Operation == e.Operation && previous.Runtime == e.Runtime {
			e.Attempt++
		}
	}
	*r.events = append(*r.events, e)
}

func Admission(ctx context.Context, started time.Time, err error) {
	outcome := "ok"
	if err != nil {
		outcome = "failed"
	}
	ms := time.Since(started).Milliseconds()
	record(ctx, Event{Stage: "queue", Operation: "workspace_admission", Outcome: outcome, Milliseconds: &ms})
}
func Probe(ctx context.Context, name string, started time.Time, err error) {
	switch name {
	case "codex", "claude", "git", "gh":
	default:
		return
	}
	outcome := "ok"
	if err != nil {
		outcome = "failed"
		var lookup *exec.Error
		if errors.As(err, &lookup) && lookup.Name == name && errors.Is(lookup.Err, exec.ErrNotFound) {
			outcome = "missing"
		}
	}
	ms := time.Since(started).Milliseconds()
	record(ctx, Event{Stage: "preflight", Operation: "runtime_lookup", Outcome: outcome, Runtime: name, Milliseconds: &ms})
}

type subprocessKey struct{}

func WithSubprocess(ctx context.Context, runtime string) context.Context {
	if ctx.Value(contextKey{}) == nil {
		return ctx
	}
	return context.WithValue(ctx, subprocessKey{}, runtime)
}

// Started records the result of os/exec Start before any child output is interpreted.
func Started(ctx context.Context, name string, at time.Time, err error) {
	runtime, _ := ctx.Value(subprocessKey{}).(string)
	if (runtime != "codex" && runtime != "claude") || runtime != name {
		return
	}
	outcome := "ok"
	if err != nil {
		outcome = "failed"
	}
	ms := time.Since(at).Milliseconds()
	record(ctx, Event{Stage: "implementation", Operation: "subprocess_start", Outcome: outcome, Runtime: runtime, Milliseconds: &ms})
}
