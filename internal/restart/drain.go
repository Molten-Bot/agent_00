// Package restart coordinates admission and quiescence for one serving process.
package restart

import (
	"context"
	"sync"
)

type Drain struct {
	mu     sync.Mutex
	resume chan struct{}
	active map[string]int
}

type Status struct {
	Draining bool           `json:"draining"`
	Safe     bool           `json:"safe_to_restart"`
	Blockers map[string]int `json:"blockers"`
}

func (d *Drain) Set(closed bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if closed && d.resume == nil {
		d.resume = make(chan struct{})
	}
	if !closed && d.resume != nil {
		close(d.resume)
		d.resume = nil
	}
}

func (d *Drain) Closed() bool {
	if d == nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.resume != nil
}

func (d *Drain) Status() Status {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := Status{Draining: d.resume != nil, Blockers: map[string]int{}}
	for k, n := range d.active {
		if n > 0 {
			s.Blockers[k] = n
		}
	}
	s.Safe = s.Draining && len(s.Blockers) == 0
	return s
}

// Begin linearizes admission with Set. A nil release means admission is closed.
func (d *Drain) Begin(reason string) func() {
	if d == nil {
		return func() {}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.resume != nil {
		return nil
	}
	return d.track(reason)
}

// Continue transfers already admitted work to a child before its parent returns.
func (d *Drain) Continue(reason string) func() {
	if d == nil {
		return func() {}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.track(reason)
}

func (d *Drain) track(reason string) func() {
	if d.active == nil {
		d.active = map[string]int{}
	}
	d.active[reason]++
	return func() { d.mu.Lock(); d.active[reason]--; d.mu.Unlock() }
}

// Wait parks recoverable work without counting idle time as execution.
// Call Begin again at the admission point since another drain can start.
func (d *Drain) Wait(ctx context.Context) error {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	resume := d.resume
	d.mu.Unlock()
	if resume == nil {
		return ctx.Err()
	}
	select {
	case <-resume:
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}
